import Foundation
import GlovCore

public enum RemoteDaemonError: Error, CustomStringConvertible {
    case connection(String)
    case incompatible(host: String)
    case outcomeUnknown(method: String, reason: String)
    case staleInput

    public var description: String {
        switch self {
        case .connection(let reason): "Remote connection failed: \(reason). Check SSH access and that the selected daemon is running; no operation was sent."
        case .incompatible(let host): "Incompatible glovd protocol on \(host); install a compatible build on the remote Mac manually. The daemon was not restarted."
        case .outcomeUnknown(let method, let reason): "Remote connection lost during \(method): \(reason). The operation may have completed; inspect remote state before retrying. Running VMs and jobs are not stopped."
        case .staleInput: "Connection changed; discarded input from the previous frame."
        }
    }
}

/// The glovd of another computer, over one SSH connection at a time. That of a Mac is reached through its forwarded Unix
/// socket: individual RPCs use separate channels, so frames do not serialize input, and it may be older than this glov.
/// Any other host has to run `glov relay`.
public actor RemoteDaemon {
    public nonisolated let host: String
    private let home: String?
    private let sshExecutable: String
    private let timeout: Duration
    private let relays: Bool
    private let answerTimeout: Duration

    private enum Transport { case tunnel(SSHTunnel), relay(RelayConnection) }
    private enum Kind { case unknown, mac, other }
    private var kind = Kind.unknown
    private var identifying: Task<Bool?, Never>?
    private var current: Transport?
    private var connecting: (id: UUID, task: Task<Transport, any Error>)?

    /// `timeout` is how long a relay may take to answer, by default longer when ssh can ask the user for a password.
    /// Without `relays`, a host that is not a Mac is refused. A relay that owes an answer for `answerTimeout` is given up.
    public init(host: String, home: String? = nil, sshExecutable: String = "/usr/bin/ssh", timeout: Duration? = nil, relays: Bool = true, answerTimeout: Duration = .seconds(30)) {
        self.host = host; self.home = home; self.sshExecutable = sshExecutable; self.relays = relays; self.answerTimeout = answerTimeout
        self.timeout = timeout ?? .seconds(isatty(STDIN_FILENO) == 0 ? 30 : 120)
    }

    /// `relayed` is added to `params` where the call goes through a relay.
    public func call(_ method: String, _ params: JSONValue?, expectedConnectionID: String? = nil, relayed: [String: JSONValue] = [:]) async throws -> (result: JSONValue, connectionID: String?) {
        if [Method.copyToVM, Method.copyFromVM].contains(method), case .string(let path)? = params?["hostPath"], !path.hasPrefix("/") {
            throw RPCError(code: RPCError.invalidParams, message: "host path must be an absolute path on the remote Mac")
        }
        if [Method.guestServiceCheck, Method.guestServiceUpdate].contains(method), case .string(let path)? = params?["binary"], !path.hasPrefix("/") {
            throw RPCError(code: RPCError.invalidParams, message: "Guest Service binary must be an absolute path on the remote Mac")
        }
        while true {
            if kind == .other {
                guard relays, Relay.methods.contains(method) else {
                    throw RelayError(reason: .unsupported, description: "\(host) is not a Mac: --remote has only view, vm list, vm status and vm screenshot for it; nothing was sent (\(method))")
                }
                // Input for a connection that is gone makes no new one.
                if let expectedConnectionID {
                    guard case .relay(let relay)? = current, relay.isAlive, relay.connectionID == expectedConnectionID else { throw RemoteDaemonError.staleInput }
                }
            }
            let transport: Transport
            do { transport = try await connection() } catch is NotAMac {
                guard kind != .mac else { throw RemoteDaemonError.connection("\(host): SSH did not return the home directory; the next request can retry") }
                kind = .other
                continue
            } catch let error as RelayError {
                throw error
            } catch {
                if let ssh = error as? SSHFailure, ssh.signedIn, await isNoMac() { continue }
                throw RemoteDaemonError.connection("\(host): \(error)")
            }
            switch transport {
            case .relay(let relay):
                if let expectedConnectionID, expectedConnectionID != relay.connectionID { throw RemoteDaemonError.staleInput }
                var params = params
                if !relayed.isEmpty, case .object(let own)? = params { params = .object(own.merging(relayed) { $1 }) }
                return (try await relay.call(method, params), relay.connectionID)
            case .tunnel(let tunnel):
                do {
                    let reply = try await tunnel.client.callOnSocket(method, params, remote: (host, tunnel.id.uuidString), expectedConnectionID: expectedConnectionID)
                    kind = .mac
                    return (Relay.clean(reply.result, of: method), reply.connectionID)
                } catch let error as RPCError {
                    kind = .mac
                    throw RPCError(code: error.code, message: Relay.clean(error.message, separator: "\n"))
                } catch RemoteDaemonError.connection(let reason) {
                    drop(tunnel)
                    if await isNoMac() { continue }
                    throw RemoteDaemonError.connection("\(host): \(reason)")
                } catch let error as RemoteDaemonError {
                    kind = .mac
                    if case .outcomeUnknown = error { drop(tunnel) }
                    throw error
                } catch {
                    drop(tunnel)
                    if await isNoMac() { continue }  // its ssh may have ended just as the socket appeared
                    throw RemoteDaemonError.connection("\(host): \(error)")
                }
            }
        }
    }

    private func drop(_ tunnel: SSHTunnel) {
        if case .tunnel(let now)? = current, now === tunnel { current = nil }
    }

    private func connection() async throws -> Transport {
        switch current {
        case .tunnel(let tunnel)?:
            if tunnel.process.isRunning { return .tunnel(tunnel) }
            current = nil
            throw SSHFailure(message: "SSH connection ended; the next request can reconnect")
        case .relay(let relay)?:
            if relay.isAlive { return .relay(relay) }
            current = nil
        case nil: break
        }
        if connecting == nil {
            let host = host, home = home, executable = sshExecutable, timeout = timeout, answerTimeout = answerTimeout, relayed = kind == .other
            connecting = (UUID(), Task {
                relayed
                    ? .relay(try await RelayConnection.open(host: host, home: home, executable: executable, options: SSHTunnel.options(), timeout: timeout, answerTimeout: answerTimeout))
                    : .tunnel(try await SSHTunnel.open(host: host, home: home, executable: executable))
            })
        }
        let attempt = connecting!
        do {
            let transport = try await attempt.task.value
            if connecting?.id == attempt.id { current = transport; connecting = nil }
            return transport
        } catch {
            if connecting?.id == attempt.id { connecting = nil }
            throw error
        }
    }

    /// Finds out, once no glovd answered through a forwarded socket and unless it is known, whether the host is not a Mac.
    private func isNoMac() async -> Bool {
        if kind == .unknown {
            let host = host, executable = sshExecutable
            let task = identifying ?? Task { try? await SSHTunnel.isMac(host: host, executable: executable) }
            identifying = task
            let mac = await task.value
            identifying = nil
            if kind == .unknown, let mac { kind = mac ? .mac : .other }
        }
        return kind == .other
    }
}

/// The host showed that it is no Mac. A failure alone does not show it: a Mac's login files, or ssh, can fail once.
private struct NotAMac: Error {}

/// Process is started before publication; only Foundation's process-lifetime operations are used afterwards.
private final class SSHTunnel: @unchecked Sendable {
    let id = UUID()
    let process: Process
    let client: DaemonClient
    private let directory: String
    private let input: Pipe

    init(process: Process, client: DaemonClient, directory: String, input: Pipe) {
        self.process = process; self.client = client; self.directory = directory; self.input = input
    }

    deinit {
        try? input.fileHandleForWriting.close()
        if process.isRunning { process.terminate() }
        try? FileManager.default.removeItem(atPath: directory)
    }

    static func options() -> [String] {
        let options = ["-T", "-o", "ConnectTimeout=10", "-o", "ServerAliveInterval=5", "-o", "ServerAliveCountMax=2", "-o", "ControlPath=none", "-o", "LogLevel=ERROR"]
        return isatty(STDIN_FILENO) == 0 ? options + ["-o", "BatchMode=yes"] : options
    }

    /// Has every shell print what it runs on: Windows sets OS to Windows_NT, which cmd reads as %OS%, PowerShell as $env:OS
    /// and Git Bash as $OS.
    static let identify = "echo glov-os/%OS%/$OS/$env:OS; uname -s"

    /// Whether `host` runs macOS, or nil if it did not say.
    static func isMac(host: String, executable: String) async throws -> Bool? {
        try await Blocking.run {
            let lines = try run(executable, options() + ["--", host, identify], errors: FileHandle.nullDevice).output?.split(whereSeparator: \.isNewline) ?? []
            // A profile may print before either.
            if lines.contains(where: { $0.contains("glov-os/") && $0.contains("Windows_NT") }) || lines.last?.hasSuffix("Linux") == true { return false }
            return lines.last?.hasSuffix("Darwin") == true ? true : nil
        }
    }

    /// `output` is nil when that did not end by itself: ssh was killed, or printed over the bound.
    private static func run(_ executable: String, _ arguments: [String], errors: FileHandle) throws -> (status: Int32, output: String?) {
        let process = Process(), output = Pipe()
        process.executableURL = URL(fileURLWithPath: executable)
        process.arguments = arguments
        process.standardInput = FileHandle.nullDevice
        process.standardOutput = output
        process.standardError = errors
        let exited = DispatchSemaphore(value: 0)
        process.terminationHandler = { _ in exited.signal() }
        try process.run()
        var data = Data(), whole = true
        while case let more = output.fileHandleForReading.availableData, !more.isEmpty {
            data += more
            if data.count > Relay.maxNoise { process.terminate(); whole = false; break }
        }
        exited.wait()
        whole = whole && process.terminationReason == .exit
        return (process.terminationStatus, whole ? String(decoding: data, as: UTF8.self) : nil)
    }

    static func open(host: String, home: String?, executable: String) async throws -> SSHTunnel {
        try await Blocking.run {
            var template = Array("/tmp/glov-remote.XXXXXX".utf8CString)
            guard let path = mkdtemp(&template) else { throw POSIXError(.EIO) }
            let directory = String(cString: path)
            var retained = false
            defer { if !retained { try? FileManager.default.removeItem(atPath: directory) } }
            let logPath = directory + "/ssh.log"
            FileManager.default.createFile(atPath: logPath, contents: nil, attributes: [.posixPermissions: 0o600])
            let log = try FileHandle(forWritingTo: URL(fileURLWithPath: logPath))
            defer { try? log.close() }
            let options = options()
            let root: String
            if let home { root = home } else {
                let (status, output) = try run(executable, options + ["--", host, "printf '%s/Library/Application Support/glov\\n' \"$HOME\""], errors: log)
                guard let output else { throw SSHFailure(message: "SSH was interrupted, or printed over \(Relay.maxNoise >> 10) KiB, before it returned the home directory") }
                if status == 255 { throw SSHFailure(message: diagnostics(logPath) + " (ran \(executable))") }
                guard status == 0 else {
                    let said = diagnostics(logPath)
                    if Relay.names("printf", asNotFoundIn: said) { throw NotAMac() }  // every shell of a Mac has it
                    throw SSHFailure(message: "SSH did not return the home directory (status \(status)): \(said)", signedIn: true)
                }
                root = output.trimmingCharacters(in: .newlines)
            }
            guard root.hasPrefix("/"), !root.contains(":"), !root.unicodeScalars.contains(where: { CharacterSet.controlCharacters.contains($0) }) else {
                // Perhaps a Mac whose shell's profile prints something too.
                throw SSHFailure(message: "SSH did not return an absolute remote root; use --remote-home with its absolute path", signedIn: true)
            }
            let remoteSocket = root + "/glovd.sock", localSocket = directory + "/daemon.sock"
            guard remoteSocket.utf8.count < 104 else { throw SSHFailure(message: "remote daemon socket path exceeds 103 bytes") }
            let process = Process(), input = Pipe()
            process.executableURL = URL(fileURLWithPath: executable)
            // The remote cat exits on parent EOF, so abrupt client exit does not leave an ssh -N process behind.
            process.arguments = options + ["-o", "ExitOnForwardFailure=yes", "-L", localSocket + ":" + remoteSocket, "--", host, "exec /bin/cat >/dev/null"]
            process.standardInput = input
            process.standardOutput = FileHandle.nullDevice
            process.standardError = log
            try process.run()
            let transport = SSHTunnel(process: process, client: DaemonClient(socketPath: localSocket), directory: directory, input: input)
            for _ in 0..<600 {
                if FileManager.default.fileExists(atPath: localSocket) { retained = true; return transport }
                if !process.isRunning {
                    let signedIn = process.terminationReason == .exit && process.terminationStatus != 255
                    throw SSHFailure(message: diagnostics(logPath) + (signedIn ? "" : " (ran \(executable))"), signedIn: signedIn)
                }
                Thread.sleep(forTimeInterval: 0.05)
            }
            throw SSHFailure(message: "SSH forwarding did not become ready within 30 seconds; check SSH authentication")
        }
    }

    private static func diagnostics(_ path: String) -> String {
        guard let data = try? Data(contentsOf: URL(fileURLWithPath: path)), !data.isEmpty else { return "SSH exited before the forward became ready" }
        return Relay.clean(String(decoding: data.suffix(4096), as: UTF8.self), separator: "\n")
    }
}

private struct SSHFailure: Error, CustomStringConvertible {
    let message: String
    /// The host's shell ran, and failed.
    var signedIn = false
    var description: String { message }
}
