import Foundation
import GlovCore
import GlovDaemonAPI

/// `share.sync`: mirrors a share's host folder into its guest path through the Guest Service's `sync.manifest` and
/// `sync.apply` (docs/guest-protocol.md, "Share sync").
extension VMGuestService {
    /// A `sync.apply` call stays well under the 1 MiB frame: data is base64 (4/3) and each op carries its path.
    static let applyBudget = 900 * 1024
    static let applyChunk = 512 * 1024
    static let applyMaxOps = 256

    /// Runs the sync in a task of its own, kept in `syncing`, so that `glov vm guest update --force` can cancel it; cancelling
    /// the caller (its client went away) cancels it too.
    func shareSync(_ share: VMConfig.Share, subdir: String, verify: Bool, cacheDirectory: String) async throws -> Results.ShareSync {
        guard !isUpdating, syncing[share.name] == nil else {
            throw RPCError(code: RPCError.failed, message: "a sync of share \(share.name) is already running on VM \(config.name)")
        }
        // The task frees the share itself, so that whoever awaits it (Guest Service update) finds the share free. It runs on
        // this actor, so not before the entry below is made.
        syncProgress[share.name] = SyncStage(label: subdir.isEmpty ? share.name : share.name + "/" + subdir, started: clock.now)
        let task = Task {
            defer { syncing[share.name] = nil; syncProgress[share.name] = nil }
            return try await syncCancellably(share, subdir: subdir, verify: verify, cacheDirectory: cacheDirectory)
        }
        syncing[share.name] = task
        return try await withTaskCancellationHandler { try await task.value } onCancel: { task.cancel() }
    }

    /// Where a running sync is; `share.status` adds what the guest reports.
    struct SyncStage {
        var label: String
        var stage = "starting"
        var started: ContinuousClock.Instant
        var sentBytes = 0
        var totalBytes = 0
    }

    /// The running syncs (of `share` only, when given), each with the guest's `sync.status` while the guest is busy
    /// with it. A Guest Service without `sync.status`, or one that does not answer within 5 s, leaves `guest` nil.
    func shareStatus(_ share: String?) async -> [Results.SyncProgress] {
        var list: [Results.SyncProgress] = []
        for (name, s) in syncProgress.sorted(by: { $0.key < $1.key }) where share == nil || share == name {
            var p = Results.SyncProgress(
                share: s.label, stage: s.stage, seconds: (clock.now - s.started) / .seconds(1), sentBytes: s.sentBytes, totalBytes: s.totalBytes)
            if s.stage == "guest listing" || s.stage == "applying",
                let r = try? await client.syncStatus(share: name), r.busy
            {
                p.guest = .init(phase: r.phase, path: r.path, files: r.files, bytes: r.bytes, seconds: r.seconds)
            }
            list.append(p)
        }
        return list
    }

    /// A listing that made no progress for `syncWatch.stall`, or that the guest no longer works on while its answer is missing.
    struct SyncStalled: Error, CustomStringConvertible {
        var description: String
    }

    private func syncCancellably(_ share: VMConfig.Share, subdir: String, verify: Bool, cacheDirectory: String) async throws -> Results.ShareSync {
        let label = subdir.isEmpty ? share.name : share.name + "/" + subdir
        do {
            return try await sync(share, label: label, subdir: subdir, verify: verify, cacheDirectory: cacheDirectory)
        } catch let error as SyncStalled {
            await stopGuestSync(share)
            log("share sync of \(label) stopped: \(error)")
            throw RPCError(code: RPCError.failed, message: "share sync of \(label) to VM \(config.name) stopped: \(error)")
        } catch where Task.isCancelled {
            await stopGuestSync(share)
            log("share sync of \(label) cancelled")
            throw RPCError(code: RPCError.failed, message: "share sync of \(label) to VM \(config.name) was cancelled")
        }
    }

    /// Tells the guest to stop the share's listing or batch. Awaited, in a task of its own (the caller's is cancelled),
    /// so that the cancel reaches the guest before the next sync's first call. An older Guest Service does not know it.
    private func stopGuestSync(_ share: VMConfig.Share) async {
        await Task { try? await client.syncCancel(share: share.name) }.value
    }

    private func log(_ message: String) { DaemonLog.write("\(config.name): \(message)") }

    private func sync(_ share: VMConfig.Share, label: String, subdir: String, verify: Bool, cacheDirectory: String) async throws -> Results.ShareSync {
        let started = clock.now
        // Matching excludes runs regular expressions over every path: it runs off the actor, with the scan, so an
        // unlucky pattern cannot hold up the Guest Service's requests and heartbeats.
        let excludes = try ShareExcludes(share.exclude)
        if !subdir.isEmpty, await Blocking.run({ excludes.excludesPathOrParent(subdir, isDir: true) }) {
            throw RPCError(code: RPCError.failed, message: "\(subdir) is excluded from share \(share.name)")
        }
        var isDir = ObjCBool(false)
        guard FileManager.default.fileExists(atPath: share.hostPath, isDirectory: &isDir), isDir.boolValue, let root = HostPath.realpath(share.hostPath) else {
            throw RPCError(code: RPCError.failed, message: "the host folder of share \(share.name) is missing: \(share.hostPath); nothing was synced")
        }
        // The subdirectory comes from the caller: it must resolve to a directory inside the share, through no link.
        let scopePath = subdir.isEmpty ? root : root + "/" + subdir
        guard let real = HostPath.realpath(scopePath), FileManager.default.fileExists(atPath: real, isDirectory: &isDir), isDir.boolValue else {
            throw RPCError(code: RPCError.failed, message: "no directory \(subdir) in share \(share.name) (\(scopePath))")
        }
        guard real == scopePath else {
            throw RPCError(code: RPCError.failed, message: "\(subdir) in share \(share.name) leads through a symbolic link (to \(real)); nothing was synced")
        }

        // The scan runs on a thread of its own; it checks the flag between files, since it cannot see this task.
        let cancelled = CancelFlag()
        syncProgress[share.name]?.stage = "host scan"
        let host = try await withTaskCancellationHandler {
            try await Blocking.run {
                try HostTree.scan(
                    root: root, scope: subdir, excludes: excludes, cachePath: cacheDirectory + "/" + share.name + ".json", verify: verify,
                    cancelled: { cancelled.isSet })
            }
        } onCancel: { cancelled.set() }
        try Task.checkCancellation()
        syncProgress[share.name]?.stage = "guest listing"
        let guest = try await guestManifest(share, subdir: subdir, excludes: excludes, verify: verify)
        let guestFiles = guest.files, guestDirs = guest.dirs
        let plan = await Blocking.run {
            SyncPlan(hostFiles: host.files, hostDirs: host.dirs, guestFiles: guestFiles, guestDirs: guestDirs, excludes: excludes, untouched: host.skipped)
        }

        var ops: [GuestServiceClient.SyncOp] = [.mkdir(subdir)]
        ops += plan.deletes.map { .delete($0) }
        ops += plan.rmdirs.map { .rmdir($0) }
        ops += plan.mkdirs.map { .mkdir($0) }
        var failures: [SyncFailure] = []
        syncProgress[share.name]?.stage = "applying"
        syncProgress[share.name]?.totalBytes = plan.writes.reduce(0) { $0 + (host.files[$1]?.size ?? 0) }
        let bytes = try await apply(share, hostRoot: root, ops: ops, writes: plan.writes.map { ($0, host.files[$0]!.hash) }, failures: &failures)

        let failed = Set(failures.map(\.path))
        let limit = Results.ShareSync.listLimit
        let result = Results.ShareSync(
            share: label, guestPath: subdir.isEmpty ? share.guestPath : share.guestPath + "\\" + subdir.replacingOccurrences(of: "/", with: "\\"), written: plan.writes.count { !failed.contains($0) },
            deleted: plan.deletes.count { !failed.contains($0) }, unchanged: plan.unchanged, bytes: bytes, hostHashed: host.hashed,
            guestHashed: guest.hashed, writtenPaths: Array(plan.writes.filter { !failed.contains($0) }.prefix(limit)),
            deletedPaths: Array(plan.deletes.filter { !failed.contains($0) }.prefix(limit)), overwritten: Array(plan.overwritten.prefix(limit)),
            skipped: Array(host.skipped.sorted().prefix(limit)), seconds: (clock.now - started) / .seconds(1))
        guard failures.isEmpty else {
            var message = "share sync of \(label) to VM \(config.name) failed for \(failures.count) file(s)"
            // Windows reports replacing or deleting a held file as access denied, as it does a read-only file.
            let groups: [(String, (SyncFailure) -> Bool)] = [
                ("in use in the guest (close the program holding them, then sync again)", { $0.locked && !$0.denied }),
                ("in use or access denied in the guest (close the program holding them, or clear their read-only attribute)", { $0.locked && $0.denied }),
                ("access denied in the guest (read-only, or not writable by the Guest Service)", { !$0.locked && $0.denied }),
                ("failed", { !$0.locked && !$0.denied }),
            ]
            for (reason, matches) in groups {
                let some = failures.filter(matches)
                if !some.isEmpty { message += "; \(reason): " + some.prefix(limit).map { "\($0.path) (\($0.message))" }.joined(separator: ", ") }
            }
            message += ". The rest was synced: \(result.written) written, \(result.deleted) deleted, \(result.unchanged) unchanged"
            if !result.overwritten.isEmpty { message += "; guest changes overwritten: " + result.overwritten.joined(separator: ", ") }
            throw RPCError(code: RPCError.failed, message: message)
        }
        return result
    }

    private struct GuestTree {
        var files: [String: SyncPlan.GuestFile] = [:]
        var dirs: Set<String> = []
        var hashed = 0
    }

    /// What a guest's list may hold: it names any total, and glovd keeps the list in memory.
    private static let maxGuestEntries = 4_000_000, maxGuestListBytes = 1 << 30

    private func guestManifest(_ share: VMConfig.Share, subdir: String, excludes: ShareExcludes, verify: Bool) async throws -> GuestTree {
        var params = GuestServiceClient.SyncManifest(
            id: share.name, root: share.guestPath, subdir: subdir, verify: verify, exclude: excludes.rules, offset: 0)
        var tree = GuestTree()
        var received = 0, size = 0
        while true {
            params.offset = received
            // The first page walks and hashes the guest tree; the Guest Service answers heartbeats meanwhile, and sync.status
            // tells a long walk from a stuck one.
            let timeout: Duration = .seconds(received == 0 ? 3600 : 60)
            let request: @Sendable () async throws -> GuestServiceClient.SyncManifestPage = { [client, params] in
                try await client.syncManifest(params, timeout: timeout)
            }
            let page = try await received == 0 ? watchingProgress(share, request) : request()
            if received == 0 { tree.hashed = page.hashed }
            for e in page.entries {
                size += e.path.utf8.count + e.hash.utf8.count
                if e.dir {
                    tree.dirs.insert(e.path)
                } else {
                    tree.files[e.path] = .init(size: e.size, hash: e.hash, modified: e.modified)
                }
            }
            received += page.entries.count
            guard received <= Self.maxGuestEntries, size <= Self.maxGuestListBytes else {
                throw RPCError(code: RPCError.failed, message: "the guest lists more than \(Self.maxGuestEntries) files and folders, or too many bytes of names, in share \(share.name); exclude some")
            }
            if received >= page.total || page.entries.isEmpty { return tree }
        }
    }

    typealias SyncFailure = (path: String, message: String, locked: Bool, denied: Bool)

    private struct Batch {
        var ops: [GuestServiceClient.SyncOp] = []
        var size = 0
    }

    /// Sends `ops`, then each of `writes` (path and host hash) streamed from the host folder, in `sync.apply` calls of at
    /// most `applyBudget` bytes; the last one commits the guest manifest. Returns the bytes sent.
    private func apply(
        _ share: VMConfig.Share, hostRoot: String, ops: [GuestServiceClient.SyncOp], writes: [(path: String, hash: String)], failures: inout [SyncFailure]
    ) async throws -> Int {
        var batch = Batch()
        var sent = 0
        for op in ops {
            try await add(op, cost: 64 + op.path.utf8.count, to: &batch, share, &failures)
        }
        for w in writes {
            // Opened without following links: a file swapped for a symbolic link since the scan is refused.
            let handle: FileHandle
            do { handle = FileHandle(fileDescriptor: try HostTree.openBelow(root: hostRoot, w.path, directory: false), closeOnDealloc: true) } catch {
                failures.append((w.path, "not sent: \(error)", false, false))
                continue
            }
            defer { try? handle.close() }
            var offset = 0
            while true {
                // Up to the room left in this call, so small files share one; a fresh call takes a full chunk.
                let room = Self.applyBudget - batch.size - 200 - w.path.utf8.count
                let want = room >= 4096 ? min(Self.applyChunk, room * 3 / 4) : Self.applyChunk
                let data = try await Blocking.run { try handle.read(upToCount: want) ?? Data() }
                // A short read is the end; a file that ends on a chunk boundary gets an empty last op.
                let end = data.count < want
                let op = GuestServiceClient.SyncOp.write(w.path, offset: offset, data: data, end: end, hash: w.hash)
                try await add(op, cost: 200 + w.path.utf8.count + (data.count + 2) / 3 * 4, to: &batch, share, &failures)
                offset += data.count
                sent += data.count
                syncProgress[share.name]?.sentBytes = sent
                if end { break }
            }
        }
        try await flush(&batch, share, commit: true, &failures)
        return sent
    }

    private func add(_ op: GuestServiceClient.SyncOp, cost: Int, to batch: inout Batch, _ share: VMConfig.Share, _ failures: inout [SyncFailure]) async throws {
        if !batch.ops.isEmpty && (batch.size + cost > Self.applyBudget || batch.ops.count >= Self.applyMaxOps) {
            try await flush(&batch, share, commit: false, &failures)
        }
        batch.ops.append(op)
        batch.size += cost
    }

    private func flush(_ batch: inout Batch, _ share: VMConfig.Share, commit: Bool, _ failures: inout [SyncFailure]) async throws {
        let ops = batch.ops
        batch = Batch()
        for f in try await client.syncApply(share: share.name, root: share.guestPath, ops: ops, commit: commit) {
            failures.append((f.path, f.message, f.locked, f.denied))
        }
    }

    /// Runs `request` while asking the guest every `syncWatch.interval` how far the share's call has got; throws
    /// `SyncStalled`, naming the file it is on, once nothing moved for `syncWatch.stall`, or as soon as the guest says
    /// three times in a row that it is idle while the answer is still missing: the request or its answer was lost on the way
    ///. An older Guest Service has no sync.status: then the request just runs to its timeout.
    private func watchingProgress<Page: Sendable>(_ share: VMConfig.Share, _ request: @escaping @Sendable () async throws -> Page) async throws -> Page {
        let watch = syncWatch
        return try await withThrowingTaskGroup(of: Page?.self) { group in
            group.addTask { try await request() }
            group.addTask { [client, clock = watch.clock, name = config.name] in
                var last: [String]?
                var since = clock.now
                var idlePolls = 0
                while true {
                    try await clock.sleep(for: watch.interval)
                    let status: GuestServiceClient.SyncStatus
                    do {
                        status = try await client.syncStatus(share: share.name)
                    } catch is GuestServiceTooOld {
                        return nil
                    } catch is CancellationError {
                        throw CancellationError()
                    } catch {
                        continue  // a busy or briefly silent agent: counts as no progress
                    }
                    // The guest ends its progress before it sends the answer, and a request slow to arrive finds it idle too:
                    // three polls in a row leave both, and a wait for an earlier call's lock (10 s), time to end.
                    idlePolls = status.busy ? 0 : idlePolls + 1
                    if idlePolls >= 3 {
                        throw SyncStalled(description: "the guest is not listing, yet its listing never reached the host; "
                            + "sync again, and if this repeats, run glov vm reboot \(name)")
                    }
                    let moved = [status.phase, status.path, String(status.files), String(status.bytes)]
                    if moved != last {
                        last = moved
                        since = clock.now
                    } else if clock.now - since >= watch.stall {
                        throw SyncStalled(description: status.busy && !status.path.isEmpty
                            ? "the guest made no progress for \(watch.stall) reading \(status.path) (another program may hold it)"
                            : "the guest made no progress for \(watch.stall)")
                    }
                }
            }
            defer { group.cancelAll() }
            while let result = try await group.next() {
                if let page = result { return page }
            }
            throw CancellationError()
        }
    }
}
