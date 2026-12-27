import Foundation
import GlovCore
import GlovDaemonAPI
import Synchronization

/// The host end of `glov-peer` (docs/guest-protocol.md "Peer VMs"): lets an isolated VM sync a project to, run commands
/// on and copy files back from the Windows VMs its owner allowed (`glov peer allow`). A guest connection to vsock port
/// 4026 carries one operation. The guest is assumed hostile: the VM is known by the listener the connection came in on,
/// never by what it says; the folder on the other VM, the account and the methods are chosen here.
actor PeerRelay {
    static let maxConnections = 32
    static let maxCommands = 8
    /// What one sync or copy may carry.
    static let maxTransfer = 16 << 30
    static let firstRequest: Duration = .seconds(10)
    /// Refusals of one VM recorded per minute: a guest must not push what it did out of its log with them.
    static let maxRefusals = 20
    static let idle: Duration = .seconds(600)

    /// The running Guest Service of a VM, or why there is none, as an error the guest may read.
    typealias Target = @Sendable (_ vm: String) async throws -> VMGuestService
    /// The state of a VM, for `peer.list`.
    typealias State = @Sendable (_ vm: String) async -> String

    private let home: GlovHome
    private let dispatcher = Mutex<(target: Target, state: State)?>(nil)

    private struct Session {
        var vm: String
        var peer: String?
        var command = false
        var socket: PeerSocket
        var task: Task<Void, Never>
    }
    private var sessions: [UUID: Session] = [:]
    /// The project folders a sync or copy works in now.
    private var projects: Set<String> = []

    /// One per VM: its lock keeps two records from rotating the file twice.
    private var logs: [String: RecordLog<PeerRecord>] = [:]
    private var refusals: [String: (since: ContinuousClock.Instant, count: Int)] = [:]

    init(home: GlovHome) { self.home = home }

    nonisolated func connect(target: @escaping Target, state: @escaping State) {
        dispatcher.withLock { $0 = (target, state) }
    }

    /// What takes the connections of isolated VM `vm`, each a blocking descriptor it then owns.
    nonisolated func accept(from vm: String) -> @Sendable (Int32) -> Void {
        { fd in Task { await self.open(fd, from: vm) } }
    }

    /// Ends what `vm` does on `peer` now, whose grant is gone, and returns once its commands were told to stop.
    func end(from vm: String, to peer: String) async {
        let ending = sessions.values.filter { $0.vm == vm && $0.peer == peer }
        for s in ending {
            s.task.cancel()
            s.socket.shutdown()
        }
        for s in ending { await s.task.value }
    }

    private func open(_ fd: Int32, from vm: String) {
        let socket = PeerSocket(fd: fd)
        guard sessions.values.count(where: { $0.vm == vm }) < Self.maxConnections else {
            if let last = countRefusal(vm) { DaemonLog.write("\(vm): peer connection refused: more than \(Self.maxConnections) at once" + last) }
            return socket.close()
        }
        let id = UUID()
        // The task runs on this actor, so not before the entry below is made.
        let task = Task {
            await serve(id, socket, vm)
            socket.close()
            sessions[id] = nil
        }
        sessions[id] = Session(vm: vm, socket: socket, task: task)
    }

    private struct Open: Decodable {
        var vm: String
        var project: String
        var cwd: String?
        var argv: [String]?
    }

    private func serve(_ id: UUID, _ socket: PeerSocket, _ vm: String) async {
        guard let first = await socket.request(within: Self.firstRequest) else { return }
        do {
            let action: PeerRecord.Action
            switch first.method {
            case "peer.list": return await socket.reply(first.id, ["peers": .array(await list(vm))])
            case "peer.sync": action = .sync
            case "peer.copy": action = .copy
            case "peer.exec": action = .exec
            default: throw RPCError(code: RPCError.methodNotFound, message: "glov on the host does not know \(PeerRecord.printable(String(first.method.prefix(40)))): it is older than this VM's glov-peer")
            }
            let p = try first.decode(Open.self)
            await run(id, socket, vm, first.id, action, p)
        } catch {
            await socket.reply(first.id, error: error)
        }
    }

    private func list(_ vm: String) async -> [JSONValue] {
        var peers: [JSONValue] = []
        for grant in (try? home.loadConfig(vm))?.peers ?? [] where (try? granted(vm, grant.vm)) != nil {
            peers.append(["vm": .string(grant.vm), "state": .string(await dispatcher.withLock { $0 }?.state(grant.vm) ?? "unknown")])
        }
        return peers
    }

    /// The config of `peer`, when vm.json allows `vm` to use it now. The refusal is the same whether or not there is such a VM.
    private func granted(_ vm: String, _ peer: String) throws -> VMConfig {
        guard Self.isVMName(peer) else { throw RPCError(code: RPCError.invalidParams, message: "not a VM name") }
        guard let grant = try home.loadConfig(vm).peers?.first(where: { $0.vm == peer }), let config = try? home.loadConfig(peer), config.uuid == grant.uuid else {
            throw RPCError(code: RPCError.failed, message: "VM \(vm) is not allowed to use VM \(peer): its owner can allow it, on the host, with: glov peer allow \(vm) \(peer)")
        }
        return config
    }

    /// For an operation under way: vm.json may have been edited since it was allowed, by hand too.
    private func requireStillAllowed(_ vm: String, _ peer: String) throws {
        guard (try? granted(vm, peer))?.agentControl == true else { throw Gone(description: "stopped: VM \(vm) may no longer use VM \(peer)") }
    }

    /// One operation: checks it, does it, and records it.
    private func run(_ id: UUID, _ socket: PeerSocket, _ vm: String, _ request: JSONValue, _ action: PeerRecord.Action, _ p: Open) async {
        let started = ContinuousClock.now
        var done = Progress()
        var answered = false
        do {
            // Before the grant is read: a removal after that finds this session and ends it.
            sessions[id]?.peer = p.vm
            _ = try granted(vm, p.vm)
            guard Self.isProject(p.project) else {
                throw RPCError(code: RPCError.invalidParams, message: "the project name must be 1 to 64 letters, digits, '.', '_' or '-', and a name Windows allows; choose one with --project")
            }
            guard let target = dispatcher.withLock({ $0 })?.target else { throw CancellationError() }
            let guest = try await target(p.vm)
            let folder = Folder(vm: vm, project: p.project)
            switch action {
            case .exec: try await exec(id, socket, guest, folder, p, request, &answered, &done)
            case .sync, .copy: try await transfer(socket, guest, folder, action, request, &answered, &done)
            }
        } catch {
            done.problem = Task.isCancelled ? "stopped: the grant was removed" : "\(error)"
            if !answered {
                await socket.reply(request, error: error)
            } else if action == .exec {
                await socket.notify("exec.exit", ["error": .string(done.problem ?? "")])
            }
        }
        guard Self.isVMName(p.vm) else { return }
        if !answered {
            guard let last = countRefusal(vm) else { return }
            done.problem? += last
        }
        let record = PeerRecord(
            vm: vm, peer: p.vm, action: action, project: Self.isProject(p.project) ? p.project : nil, command: action == .exec ? p.argv : nil,
            code: done.code, bytes: done.bytes, seconds: (ContinuousClock.now - started) / .seconds(1), problem: done.problem)
        let log = logs[vm] ?? RecordLog(path: home.directory(of: vm) + "/peer.log", cap: 8 << 20)
        logs[vm] = log
        await Blocking.run { log.append(record) }
    }

    /// What to add to the log line of one more refusal of `vm`, or nil when this minute has had enough of them.
    private func countRefusal(_ vm: String) -> String? {
        let now = ContinuousClock.now
        var window = refusals[vm] ?? (now, 0)
        if now - window.since > .seconds(60) { window = (now, 0) }
        window.count += 1
        refusals[vm] = window
        return window.count < Self.maxRefusals ? "" : window.count == Self.maxRefusals ? "; further refusals are not logged for a minute" : nil
    }

    /// A directory cannot have a longer name, and the guest's text goes into the log.
    private static func isVMName(_ name: String) -> Bool { name.utf8.count <= 255 && GlovHome.isValid(name: name) }

    private struct Progress {
        var bytes = 0
        var code: Int?
        var problem: String?
    }

    /// Where a project lives on the other VM, and the Guest Service's id for its records.
    struct Folder {
        var vm: String
        var project: String
        var root: String { #"C:\glov-peer\"# + vm + #"\"# + project }
        /// The length keeps VM `a`'s project `b-c` apart from VM `a-b`'s project `c`.
        var id: String { "peer-\(vm.utf8.count)-\(vm)-\(project)" }
    }

    static func isProject(_ name: String) -> Bool { name.utf8.count <= 64 && GlovHome.isValid(name: name) && HostTree.windowsName(name) }

    /// A `/`-separated path below the folder; the Guest Service checks the same again, and that no link leads out.
    static func isBelow(_ path: String) -> Bool {
        path.isEmpty || (!path.unicodeScalars.contains { $0 == ":" || $0 == "\\" || $0.value < 0x20 }
            // By bytes, as the Guest Service splits: to Swift, a slash and a combining mark after it are one character.
            && !path.utf8.split(separator: UInt8(ascii: "/"), omittingEmptySubsequences: false).contains { ["", ".", ".."].contains(String($0)) })
    }

    private static func requireBelow(_ path: String) throws {
        guard isBelow(path) else { throw RPCError(code: RPCError.invalidParams, message: "a path must stay below the project's folder") }
    }

    // MARK: exec

    private func exec(
        _ id: UUID, _ socket: PeerSocket, _ guest: VMGuestService, _ folder: Folder, _ p: Open, _ request: JSONValue, _ answered: inout Bool, _ done: inout Progress
    ) async throws {
        guard var argv = p.argv, !argv.isEmpty else { throw RPCError(code: RPCError.invalidParams, message: "give a command") }
        let sub = p.cwd ?? ""
        try Self.requireBelow(sub)
        guard sessions.values.count(where: { $0.vm == folder.vm && $0.command }) < Self.maxCommands else {
            throw RPCError(code: RPCError.failed, message: "VM \(folder.vm) already runs \(Self.maxCommands) commands on other VMs: wait for one to end")
        }
        sessions[id]?.command = true
        let cwd = sub.isEmpty ? folder.root : folder.root + #"\"# + sub.replacingOccurrences(of: "/", with: #"\"#)
        let stat = try await guest.client.fileStat(cwd)
        guard stat.exists, stat.isDir else {
            throw RPCError(code: RPCError.failed, message: "there is no folder \(cwd) on VM \(p.vm): run glov-peer sync \(p.vm) first")
        }
        // Windows looks a relative path up from the Guest Service's folder, not from the command's.
        let program = argv[0].replacingOccurrences(of: "/", with: #"\"#)
        if program.contains(#"\"#), !program.hasPrefix(#"\"#), !program.contains(":") { argv[0] = cwd + #"\"# + program }
        let job = try await guest.startPeerJob(argv: argv, cwd: cwd)
        do {
            await socket.reply(request, job.leased ? [:] : ["note": .string("the Guest Service of VM \(p.vm) is older than the host's glov: if either restarts, this command may run on there. Its owner can update it, on the host, with: glov vm guest update \(p.vm)")])
            answered = true
            let code = try await follow(job, on: guest, for: folder.vm, socket, &done)
            await guest.endPeerJob(job.id)
            done.code = code
            await socket.notify("exec.exit", ["code": .int(code)])
        } catch {
            // In a task of its own: this one may be cancelled, and the command must stop all the same.
            await Task { await guest.endPeerJob(job.id) }.value
            throw error
        }
    }

    private struct Gone: Error, CustomStringConvertible { var description: String }

    /// Sends the command's output as it is written, until it exits. The guest closing its end (Ctrl+C) ends it.
    private func follow(_ job: (id: String, logPath: String, leased: Bool), on guest: VMGuestService, for vm: String, _ socket: PeerSocket, _ done: inout Progress) async throws -> Int {
        let log = try FileHandle(forReadingFrom: URL(fileURLWithPath: job.logPath))
        defer { try? log.close() }
        let left = CancelFlag()
        let watch = Task {
            await socket.waitForEnd()
            left.set()
        }
        // The watch ends with the socket's read side, so nothing reads the descriptor once it is closed.
        func stopWatching() async { socket.shutdownRead(); await watch.value }
        do {
            var silent: Duration = .zero
            var checked = ContinuousClock.now
            while true {
                try Task.checkCancellation()
                if left.isSet { throw Gone(description: "stopped: glov-peer ended") }
                if ContinuousClock.now - checked > .seconds(1) {
                    try requireStillAllowed(vm, guest.config.name)
                    checked = .now
                }
                let state = await guest.peerJobState(job.id)
                if state.total > done.bytes {
                    let want = min(state.total - done.bytes, 256 << 10)
                    let data = try await Blocking.run { try log.read(upToCount: want) ?? Data() }
                    guard !data.isEmpty else { throw Gone(description: "the command's output is no longer there") }
                    guard await socket.notify("exec.output", ["data": .string(data.base64EncodedString())]) else { throw Gone(description: "stopped: glov-peer ended") }
                    done.bytes += data.count
                    continue
                }
                if state.overflowed { throw Gone(description: "stopped: the command wrote more than \(await guest.maxPeerOutput >> 20) MiB") }
                if let code = state.code {
                    await stopWatching()
                    return code
                }
                if state.lost { throw Gone(description: "lost the command: the VM or its Guest Service stopped") }
                silent = await guest.isReady ? .zero : silent + .milliseconds(50)
                if silent > .seconds(60) { throw Gone(description: "lost the command: the VM no longer answers") }
                // shortcut: polling, as execRun does; at most maxCommands per VM poll at once.
                try await Task.sleep(for: .milliseconds(50))
            }
        } catch {
            await stopWatching()
            throw error
        }
    }

    // MARK: sync and copy

    private struct Listing: Decodable { var subdir: String?; var offset: Int? }
    private struct Read: Decodable { var path: String; var offset: Int }
    private struct Apply: Decodable { var ops: [GuestServiceClient.SyncOp]; var commit: Bool }

    /// Serves the guest's `sync.*` calls on the project's folder until it closes the connection.
    private func transfer(
        _ socket: PeerSocket, _ guest: VMGuestService, _ folder: Folder, _ action: PeerRecord.Action, _ request: JSONValue, _ answered: inout Bool,
        _ done: inout Progress
    ) async throws {
        let what = "\(action.rawValue) of \(folder.vm)'s project \(folder.project)"
        // Windows folds case, so two spellings are one folder.
        let key = "\(guest.config.name)/\(folder.id)".lowercased()
        guard projects.insert(key).inserted else {
            throw RPCError(code: RPCError.failed, message: "a sync or copy of project \(folder.project) is already running on VM \(guest.config.name)")
        }
        defer { projects.remove(key) }
        let work = try await guest.beginPeerWork(what)
        await socket.reply(request, ["path": .string(folder.root)])
        answered = true
        var committed = action == .copy
        var failure: (any Error)?
        do {
            while let call = await socket.request(within: Self.idle) {
                try Task.checkCancellation()
                try requireStillAllowed(folder.vm, guest.config.name)
                do {
                    try await socket.reply(call.id, answer(call, guest, folder, action, &done, &committed))
                } catch {
                    try Task.checkCancellation()
                    await socket.reply(call.id, error: error)
                }
            }
            try Task.checkCancellation()
            if !committed { throw Gone(description: "glov-peer ended before the sync was complete") }
        } catch { failure = error }
        if !committed {
            // Drops half-written files, so that the folder holds whole ones only; not cancelled with this task.
            await Task { [client = guest.client] in
                try? await client.syncCancel(share: folder.id)
                _ = try? await client.syncApply(share: folder.id, root: folder.root, ops: [], commit: true)
            }.value
        }
        await guest.endPeerWork(work)
        if let failure { throw failure }
    }

    private func answer(
        _ call: PeerSocket.Request, _ guest: VMGuestService, _ folder: Folder, _ action: PeerRecord.Action, _ done: inout Progress, _ committed: inout Bool
    ) async throws -> JSONValue {
        func count(_ bytes: Int) throws {
            done.bytes += bytes
            guard done.bytes <= Self.maxTransfer else { throw RPCError(code: RPCError.failed, message: "more than \(Self.maxTransfer >> 30) GiB in one \(action.rawValue)") }
        }
        switch (call.method, action) {
        case ("sync.manifest", _):
            let p = try call.decode(Listing.self)
            try Self.requireBelow(p.subdir ?? "")
            let page = try await guest.client.syncManifest(
                .init(
                    id: folder.id, root: folder.root, subdir: p.subdir ?? "", verify: false,
                    exclude: action == .sync ? [.init(pattern: #"^(?:.*/)?\.git$"#, negate: false, dirOnly: false)] : [], offset: p.offset ?? 0, recorded: true),
                timeout: .seconds(600))
            return .object(["entries": try JSONValue(encoding: page.entries), "total": .int(page.total)])
        case ("sync.apply", .sync):
            let p = try call.decode(Apply.self)
            for op in p.ops { try Self.requireBelow(op.path) }
            try count(p.ops.reduce(0) { $0 + ($1.data?.count ?? 0) })
            committed = false
            let failures = try await guest.client.syncApply(share: folder.id, root: folder.root, ops: p.ops, commit: p.commit)
            committed = p.commit
            return .object(["failures": try JSONValue(encoding: failures)])
        case ("sync.read", .copy):
            let p = try call.decode(Read.self)
            try Self.requireBelow(p.path)
            let chunk = try await guest.client.syncRead(share: folder.id, root: folder.root, path: p.path, offset: p.offset)
            try count(chunk.data.count)
            return try JSONValue(encoding: chunk)
        default:
            throw RPCError(code: RPCError.methodNotFound, message: "not available in a \(action.rawValue)")
        }
    }
}

/// One guest connection, in the Guest Service's framing. It reads a frame only when asked for one, so a guest cannot fill
/// memory by sending ahead. `shutdown` may come from anyone; `close` only once nothing reads or writes any more.
final class PeerSocket: Sendable {
    static let maxFrame = 1 << 20

    struct Request: Decodable, Sendable {
        var id: JSONValue
        var method: String
        var params: JSONValue?

        func decode<T: Decodable>(_: T.Type) throws -> T {
            do { return try (params ?? [:]).decode(T.self) } catch { throw RPCError(code: RPCError.invalidParams, message: "invalid params for \(PeerRecord.printable(String(method.prefix(40))))") }
        }
    }

    private let fd: Int32
    private let closed = Mutex(false)

    init(fd: Int32) {
        self.fd = fd
        var one: Int32 = 1
        setsockopt(fd, SOL_SOCKET, SO_NOSIGPIPE, &one, socklen_t(MemoryLayout<Int32>.size))
    }

    func shutdown() { closed.withLock { if !$0 { Darwin.shutdown(fd, SHUT_RDWR) } } }
    func shutdownRead() { closed.withLock { if !$0 { Darwin.shutdown(fd, SHUT_RD) } } }
    func close() { closed.withLock { if !$0 { $0 = true; Darwin.close(fd) } } }

    /// The next request; nil when the connection ended, nothing came in time, or what came is no request.
    func request(within timeout: Duration) async -> Request? {
        await Blocking.run { [self] in
            let deadline = ContinuousClock.now + timeout
            guard let header = readExactly(4, by: deadline) else { return nil }
            let length = header.reduce(0) { $0 << 8 | Int($1) }
            guard length <= Self.maxFrame, let body = readExactly(length, by: deadline).map({ Data($0) }), !JSONNesting.isTooDeep(body) else { return nil }
            return try? JSONDecoder().decode(Request.self, from: body)
        }
    }

    /// Returns when the guest closed its end; anything it sends until then is dropped.
    func waitForEnd() async {
        await Blocking.run { [self] in
            var buffer = [UInt8](repeating: 0, count: 4096)
            while true {
                let n = buffer.withUnsafeMutableBytes { UnixSocket.readWhenReadable(fd, $0) }
                if n > 0 || (n < 0 && errno == EINTR) { continue }
                return
            }
        }
    }

    private func readExactly(_ count: Int, by deadline: ContinuousClock.Instant) -> [UInt8]? {
        var out = [UInt8](repeating: 0, count: count)
        var got = 0
        while got < count {
            let n = out.withUnsafeMutableBytes {
                UnixSocket.readWhenReadable(fd, UnsafeMutableRawBufferPointer(rebasing: $0[got...]), timeout: deadline - ContinuousClock.now)
            }
            if n < 0 && errno == EINTR { continue }
            guard n > 0 else { return nil }
            got += n
        }
        return out
    }

    func reply(_ id: JSONValue, _ result: JSONValue) async { _ = await send(["jsonrpc": "2.0", "id": id, "result": result]) }

    func reply(_ id: JSONValue, error: any Error) async {
        // The Guest Service's codes, which are what this wire speaks.
        let (code, message) = switch error {
        case GuestServiceError.remote(let code, let message): (code, message)
        case let e as RPCError where [RPCError.methodNotFound, RPCError.invalidParams].contains(e.code): (e.code, "\(e)")
        default: (GuestErrorCode.os, "\(error)")
        }
        _ = await send(["jsonrpc": "2.0", "id": id, "error": ["code": .int(code), "message": .string(message)]])
    }

    @discardableResult
    func notify(_ method: String, _ params: JSONValue) async -> Bool { await send(["jsonrpc": "2.0", "method": .string(method), "params": params]) }

    private func send(_ message: JSONValue) async -> Bool {
        let encoder = JSONEncoder()
        // Escaping base64 slashes can double a binary chunk beyond the frame limit.
        encoder.outputFormatting = .withoutEscapingSlashes
        guard let body = try? encoder.encode(message), body.count <= Self.maxFrame else {
            // The guest waits for this message, so it must not be dropped in silence.
            shutdown()
            return false
        }
        var length = UInt32(body.count).bigEndian
        let frame = Data(bytes: &length, count: 4) + body
        return await Blocking.run { [fd] in UnixSocket.write(fd: fd, frame) }
    }
}
