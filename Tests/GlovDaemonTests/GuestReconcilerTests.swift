import Foundation
import GlovCore
import Synchronization
import Testing

@testable import GlovDaemon
@testable import GlovDaemonAPI

@Suite struct GuestReconcilerTests {
    /// Deterministic signal gate for in-memory reconciler tests (no sleeps or sockets).
    private actor Gate {
        private var entered = false
        private var enteredWaiters: [CheckedContinuation<Void, Never>] = []
        private var released = false
        private var releaseWaiters: [CheckedContinuation<Void, any Error>] = []

        func waitUntilEntered() async {
            if entered { return }
            await withCheckedContinuation { enteredWaiters.append($0) }
        }

        func arriveAndPause() async throws {
            entered = true
            let waiters = enteredWaiters
            enteredWaiters.removeAll()
            for w in waiters { w.resume() }
            if released { return }
            try await withTaskCancellationHandler {
                try await withCheckedThrowingContinuation { (continuation: CheckedContinuation<Void, any Error>) in
                    if Task.isCancelled {
                        continuation.resume(throwing: CancellationError())
                        return
                    }
                    if released {
                        continuation.resume()
                        return
                    }
                    releaseWaiters.append(continuation)
                }
            } onCancel: {
                Task { await self.cancelAll() }
            }
        }

        func release() {
            released = true
            let waiters = releaseWaiters
            releaseWaiters.removeAll()
            for w in waiters { w.resume() }
        }

        private func cancelAll() {
            let waiters = releaseWaiters
            releaseWaiters.removeAll()
            for w in waiters { w.resume(throwing: CancellationError()) }
        }
    }

    private final class MemoryGuest: @unchecked Sendable {
        struct State {
            var info: GuestInfo?
            var files: [String: String] = [:]
            var events: [String] = []
            var secretsSyncs: [[String: String]] = []
            var failSecrets = false
            var failTrust = false
            var failResize = false
            var failDNS = false
            var failSSH = false
            var failPassword = false
            var passwordExpired = false
            var activeOps = 0
            var maxConcurrentOps = 0
            var onSecretsGate: Gate?
            var onTrustGate: Gate?
        }

        private let state: Mutex<State>

        init(info: GuestInfo? = GuestInfo(os: "linux", bootId: "boot-1"), files: [String: String] = [:]) {
            self.state = Mutex(State(info: info, files: files))
        }

        func withState<T>(_ body: (inout State) -> sending T) -> sending T {
            state.withLock(body)
        }

        func ops() -> GuestReconciler.GuestOps {
            GuestReconciler.GuestOps(
                sessionInfo: { self.state.withLock { $0.info } },
                request: { method, params in
                    try await self.handleRequest(method, params)
                },
                execMaintenance: { params in
                    try await self.handleExec(params)
                },
                writeFile: { path, text in
                    self.state.withLock {
                        $0.events.append("writeFile:\(path)")
                        $0.files[path] = text
                    }
                }
            )
        }

        private func enterOp() {
            state.withLock {
                $0.activeOps += 1
                if $0.activeOps > $0.maxConcurrentOps { $0.maxConcurrentOps = $0.activeOps }
            }
        }

        private func leaveOp() {
            state.withLock { $0.activeOps -= 1 }
        }

        private func handleRequest(_ method: String, _ params: JSONValue) async throws -> JSONValue {
            enterOp()
            defer { leaveOp() }
            switch method {
            case "secrets.sync":
                let gate = state.withLock { s -> Gate? in
                    s.events.append("secrets.sync")
                    var map: [String: String] = [:]
                    if case .array(let items)? = params["secrets"] {
                        for item in items {
                            if case .string(let n)? = item["name"],
                               case .string(let b64)? = item["data"],
                               let data = Data(base64Encoded: b64)
                            {
                                map[n] = String(decoding: data, as: UTF8.self)
                            }
                        }
                    }
                    s.secretsSyncs.append(map)
                    return s.onSecretsGate
                }
                if let gate { try await gate.arriveAndPause() }
                let fail = state.withLock { $0.failSecrets }
                if fail { throw GuestServiceError.remote(code: 1, message: "secrets failed") }
                return .object([:])
            case "file.stat":
                let path = params["path"]?.stringValue ?? ""
                let exists = state.withLock { $0.files[path] != nil }
                return .object(["exists": .bool(exists)])
            case "file.read":
                let path = params["path"]?.stringValue ?? ""
                let text = state.withLock { $0.files[path] ?? "" }
                return .object(["data": .string(Data(text.utf8).base64EncodedString()), "eof": .bool(true)])
            default:
                return .object([:])
            }
        }

        private func handleExec(_ params: Params.Exec) async throws -> Results.ExecRun {
            enterOp()
            defer { leaveOp() }
            let argv = params.argv
            if argv.first == "sh", argv.count >= 3 {
                let script = argv[2]
                if script.contains(GuestReconciler.trustDirectory) {
                    let gate = state.withLock { $0.onTrustGate }
                    if let gate { try await gate.arriveAndPause() }
                    let fail = state.withLock { s -> Bool in
                        s.events.append("trust")
                        return s.failTrust
                    }
                    if fail { return .init(jobId: "m", exited: true, code: 1, lost: false, tail: "trust err", lineCount: 1, logPath: "") }
                    return .init(jobId: "m", exited: true, code: 0, lost: false, tail: "changed\n", lineCount: 1, logPath: "")
                }
                if argv.count >= 5 {
                    let path = argv[4]
                    let text = params.stdin ?? ""
                    state.withLock {
                        $0.files[path] = text
                        if path == HarnessMode.markerPath {
                            $0.events.append("harnessMode")
                        } else if path == GitSignIn.signInsPath {
                            $0.events.append("gitSignIns")
                        }
                    }
                    return .init(jobId: "m", exited: true, code: 0, lost: false, tail: "", lineCount: 0, logPath: "")
                }
            }
            if argv.first == "rm", let path = argv.last {
                state.withLock { $0.files[path] = nil }
                return .init(jobId: "m", exited: true, code: 0, lost: false, tail: "", lineCount: 0, logPath: "")
            }
            if argv.first == "powershell.exe", let cmd = argv.last {
                if cmd == PendingGuestWork.windowsResizePartitionScript {
                    let fail = state.withLock { s -> Bool in
                        s.events.append("partitionResize")
                        return s.failResize
                    }
                    return .init(jobId: "m", exited: true, code: fail ? 1 : 0, lost: false, tail: fail ? "resize err" : "", lineCount: 0, logPath: "")
                }
                if cmd == CompletedGuestWork.windowsPasswordNeverExpiresScript {
                    let (fail, expired) = state.withLock { s -> (Bool, Bool) in
                        s.events.append("password")
                        return (s.failPassword, s.passwordExpired)
                    }
                    return .init(
                        jobId: "m", exited: true, code: fail ? 1 : 0, lost: false, tail: fail ? "no such user" : expired ? "expired\n" : "", lineCount: 0,
                        logPath: "")
                }
                if cmd.contains("Set-DnsClientServerAddress") {
                    let fail = state.withLock { s -> Bool in
                        s.events.append("dns")
                        return s.failDNS
                    }
                    return .init(jobId: "m", exited: true, code: fail ? 1 : 0, lost: false, tail: fail ? "dns err" : "", lineCount: 0, logPath: "")
                }
                if cmd.contains("glov-setup-openssh-server.ps1") {
                    let fail = state.withLock { s -> Bool in
                        s.events.append("ssh")
                        return s.failSSH
                    }
                    return .init(jobId: "m", exited: true, code: fail ? 1 : 0, lost: false, tail: fail ? "ssh err" : "", lineCount: 0, logPath: "")
                }
            }
            return .init(jobId: "m", exited: true, code: 0, lost: false, tail: "", lineCount: 0, logPath: "")
        }
    }

    private func linuxDesired() -> GuestReconciler.DesiredState {
        let profile = HarnessProfile.all.first { $0.name == "claude" }!
        return .init(
            tmpfsSecrets: { [("cred", "secret-val")] },
            harnessMode: { ([profile], ["claude"]) },
            gitSignIns: { [GitSignIn.Entry(name: "gh", forge: .github, hosts: ["github.com"])] },
            trust: { [.init(name: "corp", certificate: "-----BEGIN CERTIFICATE-----\nQUJD\n-----END CERTIFICATE-----\n")] },
            dns: { ["1.1.1.1"] }
        )
    }

    @Test(.timeLimit(.minutes(1)))
    func linuxSessionReconcilesInFixedOrderAndIgnoresWindowsMarkers() async throws {
        let dir = try shortTempDir()
        defer { try? FileManager.default.removeItem(atPath: dir) }
        PendingGuestWork.mark(.partitionResize, in: dir)
        PendingGuestWork.mark(.dnsReset, in: dir)
        PendingGuestWork.mark(.sshSetup, in: dir)

        let guest = MemoryGuest(info: GuestInfo(os: "linux", bootId: "b1"))
        let reconciler = GuestReconciler(vmName: "lin", vmDirectory: dir, desired: linuxDesired(), ops: guest.ops())

        await reconciler.onSession()
        let gen = await reconciler.waitForReconciliation()
        #expect(gen == 1)

        let events = guest.withState { $0.events }
        #expect(events == ["secrets.sync", "harnessMode", "gitSignIns", "trust"])
        #expect(PendingGuestWork.isPending(.partitionResize, in: dir))
        #expect(PendingGuestWork.isPending(.dnsReset, in: dir))
        #expect(PendingGuestWork.isPending(.sshSetup, in: dir))
    }

    @Test(.timeLimit(.minutes(1)))
    func windowsSessionReconcilesInFixedOrderClearsMarkersAndRespectsAllowWindowsSetup() async throws {
        let dir = try shortTempDir()
        defer { try? FileManager.default.removeItem(atPath: dir) }
        _ = try WindowsProvisioner.ensureSSHKey(in: dir, vmName: "win")
        PendingGuestWork.mark(.partitionResize, in: dir)
        PendingGuestWork.mark(.dnsReset, in: dir)
        PendingGuestWork.mark(.sshSetup, in: dir)

        let guest = MemoryGuest(info: GuestInfo(os: "windows", bootId: "w1"))
        var desired = linuxDesired()
        desired.dns = { [] }
        let reconciler = GuestReconciler(vmName: "win", vmDirectory: dir, desired: desired, ops: guest.ops())

        await reconciler.onSession()
        let gen = await reconciler.waitForReconciliation()
        #expect(gen == 1)

        let events = guest.withState { $0.events }
        #expect(events == ["partitionResize", "dns", "writeFile:\(WindowsAssets.tempOpenSSHScriptPath)", "ssh", "password"])
        #expect(!PendingGuestWork.isPending(.partitionResize, in: dir))
        #expect(!PendingGuestWork.isPending(.dnsReset, in: dir))
        #expect(!PendingGuestWork.isPending(.sshSetup, in: dir))

        // While installing (`allowWindowsSetup: false`), Windows setup is skipped cleanly as a no-op pass.
        PendingGuestWork.mark(.sshSetup, in: dir)
        let guest2 = MemoryGuest(info: GuestInfo(os: "windows", bootId: "w2"))
        let blocked = GuestReconciler(
            vmName: "win", vmDirectory: dir,
            desired: .init(dns: { ["1.1.1.1"] }, allowWindowsSetup: { false }), ops: guest2.ops())
        await blocked.onSession()
        #expect(await blocked.waitForReconciliation() == 1)
        #expect(guest2.withState { $0.events }.isEmpty)
        #expect(PendingGuestWork.isPending(.sshSetup, in: dir))
    }

    @Test(.timeLimit(.minutes(1)))
    func theGlovPasswordIsMadeNeverToExpireOnceAfterTheInstall() async throws {
        let dir = try shortTempDir()
        defer { try? FileManager.default.removeItem(atPath: dir) }
        let guest = MemoryGuest(info: GuestInfo(os: "windows", bootId: "w1"))
        guest.withState { $0.failPassword = true }
        let reconciler = GuestReconciler(vmName: "win", vmDirectory: dir, desired: .init(), ops: guest.ops())

        #expect(await reconciler.reconcile(.passwordNeverExpires)?.contains("cannot keep the glov account's password from expiring") == true)
        #expect(!CompletedGuestWork.isDone(.passwordNeverExpires, in: dir), "a failure is tried again at the next session")

        guest.withState { $0.failPassword = false; $0.passwordExpired = true }
        #expect(await reconciler.reconcile(.passwordNeverExpires) == nil)
        #expect(CompletedGuestWork.isDone(.passwordNeverExpires, in: dir))

        await reconciler.onSession()
        _ = await reconciler.waitForReconciliation()
        #expect(guest.withState { $0.events }.filter { $0 == "password" }.count == 2, "done once, not at every boot")
    }

    @Test func thePasswordScriptOnlyChangesAnExpiringPassword() {
        let script = CompletedGuestWork.windowsPasswordNeverExpiresScript
        #expect(script.contains("if ($u.PasswordExpires)"))
        #expect(script.contains("Set-LocalUser -Name glov -PasswordNeverExpires $true"))
    }

    @Test(.timeLimit(.minutes(1)))
    func windowsSetupUnlocksAfterInstallCompletesOnSameReconciler() async throws {
        let dir = try shortTempDir()
        defer { try? FileManager.default.removeItem(atPath: dir) }
        _ = try WindowsProvisioner.ensureSSHKey(in: dir, vmName: "win")
        PendingGuestWork.mark(.partitionResize, in: dir)
        PendingGuestWork.mark(.sshSetup, in: dir)

        let installed = Mutex(false)
        let guest = MemoryGuest(info: GuestInfo(os: "windows", bootId: "w1"))
        let reconciler = GuestReconciler(
            vmName: "win", vmDirectory: dir,
            desired: .init(dns: { ["1.1.1.1"] }, allowWindowsSetup: { installed.withLock { $0 } }),
            ops: guest.ops())

        // While install is running, session pass and on-demand calls skip Windows setup and preserve markers.
        await reconciler.onSession()
        let gen1 = await reconciler.waitForReconciliation()
        #expect(gen1 == 1)
        #expect(await reconciler.reconcile(.dns) == nil)
        #expect(await reconciler.reconcile(.ssh) == nil)
        #expect(guest.withState { $0.events }.isEmpty)
        #expect(PendingGuestWork.isPending(.partitionResize, in: dir))
        #expect(PendingGuestWork.isPending(.sshSetup, in: dir))

        // Once finishInstall clears config.install, the same reconciler unlocks on-demand and session reconciliation.
        installed.withLock { $0 = true }
        #expect(await reconciler.reconcile(.dns) == nil)
        #expect(await reconciler.reconcile(.ssh) == nil)
        #expect(!PendingGuestWork.isPending(.sshSetup, in: dir))

        await reconciler.onSession()
        #expect(await reconciler.waitForReconciliation(after: gen1) == 2)
        #expect(!PendingGuestWork.isPending(.partitionResize, in: dir))
        #expect(guest.withState { $0.events } == ["dns", "writeFile:\(WindowsAssets.tempOpenSSHScriptPath)", "ssh", "partitionResize", "dns", "password"])
    }

    @Test(.timeLimit(.minutes(1)))
    func singleSettingFailureContinuesPassAndKeepsFailedMarker() async throws {
        let dir = try shortTempDir()
        defer { try? FileManager.default.removeItem(atPath: dir) }

        let linuxGuest = MemoryGuest(info: GuestInfo(os: "linux", bootId: "b1"))
        linuxGuest.withState { $0.failSecrets = true }
        let linuxReconciler = GuestReconciler(vmName: "lin", vmDirectory: dir, desired: linuxDesired(), ops: linuxGuest.ops())
        await linuxReconciler.onSession()
        #expect(await linuxReconciler.waitForReconciliation() == 1)
        #expect(linuxGuest.withState { $0.events } == ["secrets.sync", "harnessMode", "gitSignIns", "trust"])

        _ = try WindowsProvisioner.ensureSSHKey(in: dir, vmName: "win")
        PendingGuestWork.mark(.partitionResize, in: dir)
        PendingGuestWork.mark(.dnsReset, in: dir)
        PendingGuestWork.mark(.sshSetup, in: dir)
        let winGuest = MemoryGuest(info: GuestInfo(os: "windows", bootId: "w1"))
        winGuest.withState { $0.failResize = true; $0.failDNS = true }
        let winReconciler = GuestReconciler(vmName: "win", vmDirectory: dir, desired: .init(dns: { [] }), ops: winGuest.ops())
        await winReconciler.onSession()
        #expect(await winReconciler.waitForReconciliation() == 1)
        #expect(winGuest.withState { $0.events } == ["partitionResize", "dns", "writeFile:\(WindowsAssets.tempOpenSSHScriptPath)", "ssh", "password"])
        #expect(PendingGuestWork.isPending(.partitionResize, in: dir))
        #expect(PendingGuestWork.isPending(.dnsReset, in: dir))
        #expect(!PendingGuestWork.isPending(.sshSetup, in: dir))
    }

    @Test(.timeLimit(.minutes(1)))
    func newSessionCancelsObsoleteInFlightPassWithoutOverlapping() async throws {
        let dir = try shortTempDir()
        defer { try? FileManager.default.removeItem(atPath: dir) }

        let gate = Gate()
        let guest = MemoryGuest(info: GuestInfo(os: "linux", bootId: "b1"))
        guest.withState { $0.onSecretsGate = gate }
        let reconciler = GuestReconciler(vmName: "lin", vmDirectory: dir, desired: linuxDesired(), ops: guest.ops())

        await reconciler.onSession()
        await gate.waitUntilEntered()

        // Second session opens while first is blocked on secrets.sync: first pass cancels before later settings.
        guest.withState { $0.onSecretsGate = nil }
        await reconciler.onSession()
        await gate.release()

        let gen = await reconciler.waitForReconciliation()
        #expect(gen == 1)
        #expect(guest.withState { $0.maxConcurrentOps } == 1)
        #expect(guest.withState { $0.events } == ["secrets.sync", "secrets.sync", "harnessMode", "gitSignIns", "trust"])
    }

    @Test(.timeLimit(.minutes(1)))
    func stopCancelsInFlightPassAndWakesWaiters() async throws {
        let dir = try shortTempDir()
        defer { try? FileManager.default.removeItem(atPath: dir) }

        let gate = Gate()
        let guest = MemoryGuest(info: GuestInfo(os: "linux", bootId: "b1"))
        guest.withState { $0.onSecretsGate = gate }
        let reconciler = GuestReconciler(vmName: "lin", vmDirectory: dir, desired: linuxDesired(), ops: guest.ops())

        await reconciler.onSession()
        await gate.waitUntilEntered()
        let waiter = Task { await reconciler.waitForReconciliation() }
        await reconciler.stop()
        let gen = await waiter.value
        #expect(gen == 0)
        #expect(guest.withState { $0.events } == ["secrets.sync"])
    }

    @Test(.timeLimit(.minutes(1)))
    func onDemandReconcileSerializesBehindPassAndReturnsSettingError() async throws {
        let dir = try shortTempDir()
        defer { try? FileManager.default.removeItem(atPath: dir) }

        let gate = Gate()
        let guest = MemoryGuest(info: GuestInfo(os: "linux", bootId: "b1"))
        guest.withState { $0.onSecretsGate = gate }
        let reconciler = GuestReconciler(vmName: "lin", vmDirectory: dir, desired: linuxDesired(), ops: guest.ops())

        await reconciler.onSession()
        await gate.waitUntilEntered()

        guest.withState { $0.failTrust = true }
        let onDemand = Task { await reconciler.reconcile(.trust) }
        await gate.release()

        let error = await onDemand.value
        #expect(error?.contains("cannot update the trust store") == true)
        #expect(await reconciler.waitForReconciliation() == 1)
        #expect(guest.withState { $0.maxConcurrentOps } == 1)
        #expect(guest.withState { $0.events } == ["secrets.sync", "harnessMode", "gitSignIns", "trust", "trust"])
    }

    @Test(.timeLimit(.minutes(1)))
    func updatingDefersSessionPassesAndReplaysOnCompletionWhileOnDemandRunsImmediately() async throws {
        let dir = try shortTempDir()
        defer { try? FileManager.default.removeItem(atPath: dir) }

        let guest = MemoryGuest(info: GuestInfo(os: "linux", bootId: "b1"))
        let reconciler = GuestReconciler(vmName: "lin", vmDirectory: dir, desired: linuxDesired(), ops: guest.ops())

        await reconciler.setUpdating(true)
        await reconciler.onSession()
        #expect(await reconciler.completedPasses == 0)
        #expect(guest.withState { $0.events }.isEmpty)

        // On-demand calls stay immediate even while updating.
        let problem = await reconciler.reconcile(.trust)
        #expect(problem == nil)
        #expect(guest.withState { $0.events } == ["trust"])
        #expect(await reconciler.completedPasses == 0)

        let waiter = Task { await reconciler.waitForReconciliation() }
        await reconciler.setUpdating(false)
        #expect(await waiter.value == 1)
        #expect(guest.withState { $0.events } == ["trust", "secrets.sync", "harnessMode", "gitSignIns", "trust"])
    }

    @Test(.timeLimit(.minutes(1)))
    func holdsTmpfsSecretsTracksBootIdAcrossFailuresAndReboots() async throws {
        let dir = try shortTempDir()
        defer { try? FileManager.default.removeItem(atPath: dir) }

        let secrets = Mutex<[(name: String, value: String)]>([])
        let guest = MemoryGuest(info: GuestInfo(os: "linux", bootId: "boot-1"))
        let reconciler = GuestReconciler(
            vmName: "lin", vmDirectory: dir,
            desired: .init(tmpfsSecrets: { secrets.withLock { $0 } }),
            ops: guest.ops())

        #expect(await reconciler.holdsTmpfsSecrets == false)
        await reconciler.onSession()
        #expect(await reconciler.waitForReconciliation() == 1)
        #expect(await reconciler.holdsTmpfsSecrets == false)

        // Failed delivery still conservatively marks secretsBoot for a non-empty list.
        secrets.withLock { $0 = [("cred", "v1")] }
        guest.withState { $0.failSecrets = true }
        let problem = await reconciler.reconcile(.tmpfsSecrets)
        #expect(problem?.contains("cannot deliver tmpfs secrets") == true)
        #expect(await reconciler.holdsTmpfsSecrets == true)

        // Disconnected guest conservatively reports true until the new boot reports a different bootId.
        guest.withState { $0.info = nil }
        #expect(await reconciler.holdsTmpfsSecrets == true)

        guest.withState { $0.info = GuestInfo(os: "linux", bootId: "boot-2"); $0.failSecrets = false }
        #expect(await reconciler.holdsTmpfsSecrets == false)
    }

    @Test(.timeLimit(.minutes(1)))
    func noOpSessionsSatisfyWaitForReconciliation() async throws {
        let dir = try shortTempDir()
        defer { try? FileManager.default.removeItem(atPath: dir) }

        let guest = MemoryGuest(info: nil)
        let reconciler = GuestReconciler(vmName: "lin", vmDirectory: dir, desired: .init(), ops: guest.ops())

        await reconciler.onSession()
        #expect(await reconciler.waitForReconciliation() == 1)

        guest.withState { $0.info = GuestInfo(os: "linux", bootId: "b1") }
        let before = await reconciler.completedPasses
        await reconciler.onSession()
        #expect(await reconciler.waitForReconciliation(after: before) == 2)
    }

    @Test func pendingGuestWorkMarkersKeepExpectedFilenamesAndPermissions() throws {
        let dir = try shortTempDir()
        defer { try? FileManager.default.removeItem(atPath: dir) }

        #expect(PendingGuestWork.partitionResize.rawValue == "resize-partition")
        #expect(PendingGuestWork.dnsReset.rawValue == "reset-dns")
        #expect(PendingGuestWork.sshSetup.rawValue == "setup-ssh")

        for work in PendingGuestWork.allCases {
            #expect(!PendingGuestWork.isPending(work, in: dir))
            PendingGuestWork.mark(work, in: dir)
            #expect(PendingGuestWork.isPending(work, in: dir))
            let attrs = try FileManager.default.attributesOfItem(atPath: work.path(in: dir))
            #expect(attrs[.posixPermissions] as? Int == 0o600)
            PendingGuestWork.clear(work, in: dir)
            #expect(!PendingGuestWork.isPending(work, in: dir))
        }
    }

    @Test func failedPartitionResizeKeepsMarkerAndGuardsNonRecoveryPartitions() async throws {
        let dir = try shortTempDir()
        defer { try? FileManager.default.removeItem(atPath: dir) }

        let script = PendingGuestWork.windowsResizePartitionScript
        #expect(script.contains("{de94bba4-06d1-4d40-a16a-bfd50179d6ac}"))
        #expect(script.contains("reagentc /disable"))
        #expect(script.contains("delete partition override"))
        #expect(script.contains("Resize-Partition -DriveLetter C -Size $s"))

        PendingGuestWork.mark(.partitionResize, in: dir)
        let guest = MemoryGuest(info: GuestInfo(os: "windows", bootId: "w1"))
        guest.withState { $0.failResize = true }
        let reconciler = GuestReconciler(
            vmName: "win", vmDirectory: dir,
            desired: .init(allowWindowsSetup: { true }), ops: guest.ops())

        let err = await reconciler.reconcile(.partitionResize)
        #expect(err?.contains("cannot expand Windows system partition") == true)
        #expect(PendingGuestWork.isPending(.partitionResize, in: dir))

        guest.withState { $0.failResize = false }
        #expect(await reconciler.reconcile(.partitionResize) == nil)
        #expect(!PendingGuestWork.isPending(.partitionResize, in: dir))
    }
}

private extension JSONValue {
    var stringValue: String? {
        if case .string(let s) = self { return s }
        return nil
    }
}
