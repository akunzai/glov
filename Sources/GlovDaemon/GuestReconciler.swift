import Foundation
import GlovCore
import GlovDaemonAPI

/// Host-side pending-work marker files stored inside a VM's directory until the next Guest Service session completes them.
enum PendingGuestWork: String, Sendable, Equatable, CaseIterable {
    case partitionResize = "resize-partition"
    case dnsReset = "reset-dns"
    case proxyReset = "reset-egress-proxy"
    case sshSetup = "setup-ssh"

    static let windowsResizePartitionScript = #"""
        $ErrorActionPreference = 'Stop'; $c = Get-Partition -DriveLetter C; $disk = Get-Disk -Number $c.DiskNumber; $s = (Get-PartitionSupportedSize -DriveLetter C).SizeMax; if (($disk.Size - ($c.Offset + $s)) -gt 16MB) { $after = @(Get-Partition -DiskNumber $c.DiskNumber | Where-Object { $_.Offset -ge ($c.Offset + $c.Size) } | Sort-Object PartitionNumber -Descending); $blocked = @($after | Where-Object { $_.Type -ne 'Recovery' -and ([string]$_.GptType).ToLowerInvariant() -ne '{de94bba4-06d1-4d40-a16a-bfd50179d6ac}' }); if ($blocked.Count -gt 0) { $desc = ($blocked | ForEach-Object { "partition $($_.PartitionNumber) ($($_.Type))" }) -join ', '; Write-Error "cannot expand C: past $desc"; exit 1 }; if ($after.Count -gt 0) { $ErrorActionPreference = 'Continue'; & reagentc /disable 2>&1 | Out-Null; foreach ($p in $after) { $dp = @("select disk $($c.DiskNumber)", "select partition $($p.PartitionNumber)", 'delete partition override') | & diskpart 2>&1; if ($LASTEXITCODE -ne 0) { Write-Error (($dp | Out-String).Trim()); exit 1 } }; $ErrorActionPreference = 'Stop'; Update-HostStorageCache | Out-Null; $s = (Get-PartitionSupportedSize -DriveLetter C).SizeMax } }; if ($c.Size -lt $s) { Resize-Partition -DriveLetter C -Size $s; $c = Get-Partition -DriveLetter C }; $rem = $disk.Size - ($c.Offset + $c.Size); if ($rem -gt 16MB) { Write-Error "C: remained at $($c.Size) bytes with $([math]::Round($rem / 1MB)) MiB unallocated"; exit 1 }; exit 0
        """#.trimmingCharacters(in: .whitespacesAndNewlines)

    func path(in directory: String) -> String {
        directory + "/" + rawValue
    }

    static func isPending(_ work: Self, in directory: String) -> Bool {
        FileManager.default.fileExists(atPath: work.path(in: directory))
    }

    static func mark(_ work: Self, in directory: String) {
        FileManager.default.createFile(atPath: work.path(in: directory), contents: Data(), attributes: [.posixPermissions: 0o600])
    }

    static func clear(_ work: Self, in directory: String) {
        try? FileManager.default.removeItem(atPath: work.path(in: directory))
    }
}

/// Host-side marker files for one-time guest work that is done: present once the work succeeded, so later sessions skip it.
enum CompletedGuestWork: String, Sendable, CaseIterable {
    case passwordNeverExpires = "password-never-expires"

    /// Windows expires a local password after 42 days by default, and AutoLogon then fails at every boot with
    /// STATUS_PASSWORD_EXPIRED, leaving the VM at the sign-in screen. The account's password is random and never typed,
    /// so it need not expire. Prints `expired` when it already had, which only a restart puts right.
    /// https://learn.microsoft.com/windows/security/threat-protection/security-policy-settings/maximum-password-age
    static let windowsPasswordNeverExpiresScript = #"""
        $ErrorActionPreference = 'Stop'; $u = Get-LocalUser -Name glov; if ($u.PasswordExpires) { if ($u.PasswordExpires -lt (Get-Date)) { Write-Output 'expired' }; Set-LocalUser -Name glov -PasswordNeverExpires $true }; exit 0
        """#.trimmingCharacters(in: .whitespacesAndNewlines)

    func path(in directory: String) -> String { directory + "/" + rawValue }
    static func isDone(_ work: Self, in directory: String) -> Bool { FileManager.default.fileExists(atPath: work.path(in: directory)) }
    static func markDone(_ work: Self, in directory: String) {
        FileManager.default.createFile(atPath: work.path(in: directory), contents: Data(), attributes: [.posixPermissions: 0o600])
    }
}

/// Reconciles host-desired guest settings serially per VM on each Guest Service session and on demand.
public actor GuestReconciler {
    public struct GuestOps: Sendable {
        public var sessionInfo: @Sendable () async -> GuestInfo?
        /// Sends a request to the Guest Service; `client` is the only caller.
        public var request: @Sendable (_ method: String, _ params: JSONValue) async throws -> JSONValue
        public var execMaintenance: @Sendable (_ params: Params.Exec) async throws -> Results.ExecRun
        public var writeFile: @Sendable (_ path: String, _ text: String) async throws -> Void

        public init(
            sessionInfo: @escaping @Sendable () async -> GuestInfo?,
            request: @escaping @Sendable (_ method: String, _ params: JSONValue) async throws -> JSONValue,
            execMaintenance: @escaping @Sendable (_ params: Params.Exec) async throws -> Results.ExecRun,
            writeFile: @escaping @Sendable (_ path: String, _ text: String) async throws -> Void
        ) {
            self.sessionInfo = sessionInfo
            self.request = request
            self.execMaintenance = execMaintenance
            self.writeFile = writeFile
        }

        /// The Guest Service's methods over `request`.
        func client(vm: String) -> GuestServiceClient {
            let request = request
            return GuestServiceClient(vm: vm) { method, params, _, _ in try await request(method, params ?? [:]) }
        }
    }

    public struct DesiredState: Sendable {
        public var tmpfsSecrets: (@Sendable () async -> [(name: String, value: String)]?)?
        public var harnessMode: (@Sendable () async -> (profiles: [HarnessProfile], subscribed: Set<String>)?)?
        public var gitSignIns: (@Sendable () async -> [GitSignIn.Entry]?)?
        public var trust: (@Sendable () async -> [VMConfig.Egress.Trust]?)?
        public var dns: (@Sendable () async -> [String]?)?
        /// Windows: whether programs are to go out through the egress proxy; nil when vm.json cannot be read.
        public var egressProxy: (@Sendable () async -> Bool?)?
        /// Windows: whether its pointer is to be the host's to show (`VMConfig.hostPointer`); nil leaves it as it is.
        public var hostPointer: (@Sendable () async -> Bool?)?
        public var allowWindowsSetup: @Sendable () async -> Bool

        public init(
            tmpfsSecrets: (@Sendable () async -> [(name: String, value: String)]?)? = nil,
            harnessMode: (@Sendable () async -> (profiles: [HarnessProfile], subscribed: Set<String>)?)? = nil,
            gitSignIns: (@Sendable () async -> [GitSignIn.Entry]?)? = nil,
            trust: (@Sendable () async -> [VMConfig.Egress.Trust]?)? = nil,
            dns: (@Sendable () async -> [String]?)? = nil,
            allowWindowsSetup: @escaping @Sendable () async -> Bool = { true }
        ) {
            self.tmpfsSecrets = tmpfsSecrets
            self.harnessMode = harnessMode
            self.gitSignIns = gitSignIns
            self.trust = trust
            self.dns = dns
            self.allowWindowsSetup = allowWindowsSetup
        }
    }

    /// Where the guest keeps `glov vm trust` certificates; update-ca-certificates reads subdirectories too.
    static let trustDirectory = "/usr/local/share/ca-certificates/glov-trust"

    /// There from before the certificates change until the bundle is made from them: the directory alone does not say
    /// whether it was.
    static let trustPending = "/etc/glov/trust-pending"

    /// A VM made before Node read the system bundle has `NODE_EXTRA_CA_CERTS` naming the egress CA alone in
    /// /etc/environment, which first boot writes once: point it at the bundle, so login shells (ssh, a harness's tmux)
    /// trust `glov vm trust` certificates too. A VM without the line (no egress CA) is left alone.
    static func nodeTrustFix(environment e: String = "/etc/environment") -> String {
        let b = CloudInitSeed.systemBundlePath
        return #"""
            if grep -q '^NODE_EXTRA_CA_CERTS=' "\#(e)" && ! grep -qx 'NODE_EXTRA_CA_CERTS=\#(b)' "\#(e)"; then
            sed 's#^NODE_EXTRA_CA_CERTS=.*#NODE_EXTRA_CA_CERTS=\#(b)#' "\#(e)" > "\#(e).glov~"; chmod 644 "\#(e).glov~"; mv -f "\#(e).glov~" "\#(e)"
            fi
            """# + "\n"
    }

    /// One script that writes the certificates to a temporary directory and swaps it in only when it differs, or
    /// when an earlier run was cut off (by an update of the Guest Service, or the VM's end). Names and PEM text are safe to embed: `TrustedCertificate` allows only `[A-Za-z0-9._-]` names and re-encodes the PEM.
    static func trustScript(_ list: [VMConfig.Egress.Trust]) -> String {
        var s = "set -e\n" + nodeTrustFix() + #"d=\#(trustDirectory); p=\#(trustPending); t=$(mktemp -d)"# + "\n"
        for item in list { s += "cat > \"$t/\(item.name).crt\" <<'GLOV_PEM'\n\(item.certificate)GLOV_PEM\n" }
        s += #"""
            if [ ! -e "$p" ]; then
            if [ -z "$(ls -A "$t")" ] && [ ! -e "$d" ]; then rm -rf "$t"; exit 0; fi
            if [ -d "$d" ] && diff -r -q "$t" "$d" >/dev/null 2>&1; then rm -rf "$t"; exit 0; fi
            fi
            mkdir -p "$(dirname "$p")"; : > "$p"
            rm -rf "$d"
            if [ -n "$(ls -A "$t")" ]; then chmod 755 "$t"; chmod 644 "$t"/*; mv "$t" "$d"; else rm -rf "$t"; fi
            update-ca-certificates --fresh >/dev/null
            rm -f "$p"
            echo changed
            """#
        return s
    }

    private let vmName: String
    private let vmDirectory: String
    private let desired: DesiredState
    private let ops: GuestOps

    /// The boot (`bootId`) that was given a `tmpfs` secret: its memory may hold one, so it takes no live snapshot.
    private var secretsBoot: String?
    private var queueTail: Task<Void, Never>?
    private var sessionTask: Task<Void, Never>?
    private var activeSessionPasses = 0
    public private(set) var completedPasses: UInt64 = 0
    private var isUpdating = false
    private var deferredSession = false
    private var stopped = false
    private var waiters: [UUID: (after: UInt64, continuation: CheckedContinuation<UInt64, Never>)] = [:]

    public init(vmName: String, vmDirectory: String, desired: DesiredState = .init(), ops: GuestOps) {
        self.vmName = vmName
        self.vmDirectory = vmDirectory
        self.desired = desired
        self.ops = ops
    }

    /// Whether the guest was given a `tmpfs` secret since it booted; a live snapshot would save it.
    public var holdsTmpfsSecrets: Bool {
        get async {
            guard let secretsBoot else { return false }
            guard let info = await ops.sessionInfo() else { return true }
            return info.bootId == secretsBoot
        }
    }

    /// Schedules a session reconciliation pass, cancelling any earlier in-flight session pass or deferring until an
    /// active Guest Service update finishes.
    public func onSession() {
        guard !stopped else { return }
        sessionTask?.cancel()
        if isUpdating {
            deferredSession = true
            return
        }
        startSessionPass()
    }

    /// Cancels any in-flight session pass and marks a session pass to replay when the update finishes.
    public func deferSession() {
        guard !stopped else { return }
        sessionTask?.cancel()
        deferredSession = true
    }

    /// Tracks whether a Guest Service update is running; clearing it replays any deferred session reconciliation.
    public func setUpdating(_ updating: Bool) {
        isUpdating = updating
        if !updating, deferredSession, !stopped {
            deferredSession = false
            startSessionPass()
        }
    }

    /// Cancels any active session pass and wakes any callers awaiting reconciliation.
    public func stop() {
        stopped = true
        deferredSession = false
        sessionTask?.cancel()
        sessionTask = nil
        wakeWaiters()
    }

    /// Reconciles one setting on demand, serialized with session passes and other on-demand calls. Runs immediately
    /// even while a Guest Service update defers automatic session passes. `endingInstall`: Windows is installed, though
    /// vm.json does not say so yet. Returns the problem, if any.
    @discardableResult
    func reconcile(_ setting: GuestSetting, force: Bool = false, endingInstall: Bool = false) async -> String? {
        let task = enqueue { await self.apply(setting, force: force, endingInstall: endingInstall) }
        return await task.value
    }

    /// Waits until a reconciliation pass after `previous` completes (with no active or deferred session pass pending),
    /// or until the reconciler stops. Returns `completedPasses`.
    @discardableResult
    public func waitForReconciliation(after previous: UInt64 = 0) async -> UInt64 {
        if stopped || (completedPasses > previous && activeSessionPasses == 0 && !deferredSession) {
            return completedPasses
        }
        let id = UUID()
        return await withTaskCancellationHandler {
            await withCheckedContinuation { continuation in
                if Task.isCancelled || stopped || (completedPasses > previous && activeSessionPasses == 0 && !deferredSession) {
                    continuation.resume(returning: completedPasses)
                    return
                }
                waiters[id] = (after: previous, continuation: continuation)
            }
        } onCancel: {
            Task { await self.cancelWaiter(id) }
        }
    }

    private func enqueue<T: Sendable>(_ body: @escaping @Sendable () async -> T) -> Task<T, Never> {
        let previous = queueTail
        let task = Task { () -> T in
            _ = await previous?.value
            return await body()
        }
        queueTail = Task { _ = await task.value }
        return task
    }

    private func startSessionPass() {
        activeSessionPasses += 1
        let previous = queueTail
        let task = Task {
            _ = await previous?.value
            await self.runSessionPass()
        }
        sessionTask = task
        queueTail = Task { _ = await task.value }
    }

    private func runSessionPass() async {
        var finished = false
        defer {
            activeSessionPasses -= 1
            if finished, !stopped { completedPasses += 1 }
            wakeWaiters()
        }
        guard !Task.isCancelled, !stopped else { return }
        let os = await ops.sessionInfo()?.os
        for setting in GuestSetting.allCases where setting.guestOS == os {
            guard !Task.isCancelled, !stopped else { return }
            _ = await apply(setting, force: false)
        }
        guard !Task.isCancelled, !stopped else { return }
        finished = true
    }

    private func cancelWaiter(_ id: UUID) {
        if let entry = waiters.removeValue(forKey: id) {
            entry.continuation.resume(returning: completedPasses)
        }
    }

    private func wakeWaiters() {
        for (id, entry) in waiters {
            if stopped || (completedPasses > entry.after && activeSessionPasses == 0 && !deferredSession) {
                waiters.removeValue(forKey: id)
                entry.continuation.resume(returning: completedPasses)
            }
        }
    }

    // MARK: settings

    /// Applies `setting` where the guest is one that has it, and answers what went wrong.
    private func apply(_ setting: GuestSetting, force: Bool, endingInstall: Bool = false) async -> String? {
        guard !Task.isCancelled, await ops.sessionInfo()?.os == setting.guestOS else { return nil }
        if setting.isWindowsSetup, !endingInstall { guard await desired.allowWindowsSetup() else { return nil } }
        return switch setting {
        case .tmpfsSecrets: await deliverSecrets()
        case .harnessMode: await applyHarnessMode(force: force)
        case .gitSignIns: await applyGitSignIns()
        case .trust: await applyTrust()
        case .egressProxy: await applyEgressProxy()
        case .partitionResize: await applyPartitionResize()
        case .dns: await applyDNS()
        case .ssh: await applySSH()
        case .passwordNeverExpires: await applyPasswordNeverExpires()
        case .hostPointer: await applyHostPointer()
        }
    }

    /// Runs `body`, and logs and answers "cannot <what>: <error>" when it fails; a cancelled pass says nothing.
    private func attempt(_ what: String, _ body: () async throws -> Void) async -> String? {
        do {
            try await body()
            return nil
        } catch {
            if error is CancellationError || Task.isCancelled { return nil }
            let problem = "cannot \(what): \(error)"
            log(problem)
            return problem
        }
    }

    private func log(_ line: String) { DaemonLog.write("\(vmName): \(line)") }

    private func deliverSecrets() async -> String? {
        // The session is asked for after the secrets: a guest that restarted meanwhile is the one that gets them.
        guard let list = await desired.tmpfsSecrets?(), let info = await ops.sessionInfo(), info.os == GuestSetting.tmpfsSecrets.guestOS,
              !Task.isCancelled
        else { return nil }
        // Before the request: a guest whose answer is lost may have written them all the same.
        if !list.isEmpty { secretsBoot = info.bootId }
        let names = list.map(\.name).joined(separator: ", ")
        return await attempt("deliver tmpfs secrets (\(names))") {
            try await ops.client(vm: vmName).secretsSync(owner: CloudInitSeed.user, secrets: list)
            log("tmpfs secrets now \(list.isEmpty ? "none" : names)")
        }
    }

    private func applyHarnessMode(force: Bool) async -> String? {
        guard let (profiles, subscribed) = await desired.harnessMode?() else { return nil }
        return await attempt("switch the harness sign-in") {
            let marker = try await readGuestText(HarnessMode.markerPath)
            if !force, HarnessMode.parseMarker(marker ?? "") == subscribed { return }
            let environment = try await readGuestText("/etc/environment") ?? ""
            let wanted = HarnessMode.environment(environment, profiles: profiles, subscribed: subscribed, vm: vmName)
            if wanted != environment { try await writeGuestText("/etc/environment", wanted, as: "system") }
            let edits = HarnessMode.edits(profiles: profiles, subscribed: subscribed, vm: vmName)
            var paths: [String] = []
            for edit in edits where !paths.contains(edit.path) { paths.append(edit.path) }
            for path in paths {
                let full = "/home/\(CloudInitSeed.user)/\(path)"
                let text = try await readGuestText(full) ?? (path.hasSuffix(".toml") ? "" : "{}")
                guard let edited = HarnessMode.apply(edits.filter { $0.path == path }, to: text, path: path) else {
                    throw RPCError(code: RPCError.failed, message: "~/\(path) is not valid JSON; fix or remove it, then glov secret login again")
                }
                // By root as that user: a session opens seconds before the console sign-in that "user" needs.
                if edited != text { try await writeGuestText(full, edited, as: CloudInitSeed.user) }
            }
            try Task.checkCancellation()
            try await writeGuestText(HarnessMode.markerPath, HarnessMode.marker(subscribed), as: "system")
            log("harnesses on subscriptions now \(subscribed.isEmpty ? "none" : subscribed.sorted().joined(separator: ", "))")
        }
    }

    private func applyGitSignIns() async -> String? {
        guard let entries = await desired.gitSignIns?() else { return nil }
        let home = "/home/\(CloudInitSeed.user)/"
        return await attempt("set up git sign-ins") {
            if !entries.isEmpty { try await put(GitSignIn.helperPath, GitSignIn.helper, as: "system", mode: "755") }
            try await put(GitSignIn.signInsPath, GitSignIn.signIns(entries), as: "system", mode: "644")
            let gitConfig = try await readGuestText(GitSignIn.gitConfigPath) ?? ""
            let wanted = GitSignIn.gitConfig(gitConfig, entries: entries)
            if wanted != gitConfig { try await writeGuestText(GitSignIn.gitConfigPath, wanted, as: "system", mode: "644") }
            // The guest user's files, written as that user by root: a VM without a harness has no console sign-in
            // for exec as the user.
            try await put(home + GitSignIn.ghHostsPath, GitSignIn.ghHosts(entries), as: CloudInitSeed.user, mode: "600")
            try await put(home + GitSignIn.glabConfigPath, GitSignIn.glabConfig(entries), as: CloudInitSeed.user, mode: "600")
            log("git sign-ins now \(entries.isEmpty ? "none" : entries.map(\.name).sorted().joined(separator: ", "))")
        }
    }

    private func applyTrust() async -> String? {
        guard let list = await desired.trust?() else { return nil }
        return await attempt("update the trust store") {
            let r = try await run("update the trust store", ["sh", "-c", Self.trustScript(list)], as: "system", timeout: 60)
            if r.tail.contains("changed") { log("trusted certificates now \(list.isEmpty ? "none" : list.map(\.name).joined(separator: ", "))") }
        }
    }

    /// Points Windows programs at the egress proxy, or takes that back after `glov vm configure --no-isolated`.
    private func applyEgressProxy() async -> String? {
        guard let on = await desired.egressProxy?(), on || isPending(.proxyReset) else { return nil }
        return await attempt("set Windows' proxy") {
            let r = try await powershell("set the proxy", WindowsEgressProxy.script(on: on), timeout: 60)
            if !on { clear(.proxyReset) }
            if r.tail.contains("changed") { log("Windows \(on ? "uses the egress proxy" : "no longer uses the egress proxy")") }
        }
    }

    private func applyPartitionResize() async -> String? {
        guard isPending(.partitionResize) else { return nil }
        return await attempt("expand Windows system partition") {
            _ = try await powershell("Resize-Partition", PendingGuestWork.windowsResizePartitionScript, timeout: 120)
            clear(.partitionResize)
            log("expanded Windows system partition")
        }
    }

    private func applyDNS() async -> String? {
        let servers = await desired.dns?() ?? []
        guard !servers.isEmpty || isPending(.dnsReset) else { return nil }
        return await attempt("\(servers.isEmpty ? "reset" : "update") guest DNS") {
            _ = try await powershell("Set-DnsClientServerAddress", VMConfigurator.windowsDNSScript(servers), timeout: 30)
            if servers.isEmpty { clear(.dnsReset) }
            log(servers.isEmpty ? "DNS servers reset to DHCP" : "DNS servers set to \(servers.joined(separator: ", "))")
        }
    }

    private func applySSH() async -> String? {
        guard isPending(.sshSetup) else { return nil }
        return await attempt("configure guest OpenSSH") {
            let pubPath = WindowsProvisioner.privateKeyPath(vmDirectory) + ".pub"
            guard let key = try? String(contentsOfFile: pubPath, encoding: .utf8).trimmingCharacters(in: .whitespacesAndNewlines), !key.isEmpty
            else { throw RPCError(code: RPCError.failed, message: "missing public key at \(pubPath)") }
            try await ops.writeFile(WindowsAssets.tempOpenSSHScriptPath, WindowsAssets.vendoredOpenSSHScript)
            let command = WindowsAssets.openSSHInstallCommand(scriptPath: WindowsAssets.tempOpenSSHScriptPath, publicKey: key)
            _ = try await run(
                "setup-openssh-server.ps1", ["powershell.exe", "-NoProfile", "-ExecutionPolicy", "Bypass", "-Command", command], timeout: 180)
            clear(.sshSetup)
            log("OpenSSH configured in guest")
        }
    }

    private func applyPasswordNeverExpires() async -> String? {
        guard !CompletedGuestWork.isDone(.passwordNeverExpires, in: vmDirectory) else { return nil }
        return await attempt("keep the glov account's password from expiring") {
            let r = try await powershell("Set-LocalUser", CompletedGuestWork.windowsPasswordNeverExpiresScript, timeout: 60)
            CompletedGuestWork.markDone(.passwordNeverExpires, in: vmDirectory)
            log(
                r.tail.contains("expired")
                    ? "the glov account's password had expired, so Windows could not sign in by itself; it no longer expires, and signing in works again from the next start"
                    : "the glov account's password no longer expires")
        }
    }

    private func applyHostPointer() async -> String? {
        guard let on = await desired.hostPointer?() else { return nil }
        return await attempt("turn the host pointer \(on ? "on" : "off")") {
            let r = try await powershell("set the display driver's HWCursor", VMDisplay.hostPointerScript(on: on), timeout: 60)
            if r.tail.contains("changed") { log("Windows \(on ? "leaves its pointer to the host" : "draws its pointer itself")") }
        }
    }

    private func isPending(_ work: PendingGuestWork) -> Bool { PendingGuestWork.isPending(work, in: vmDirectory) }
    private func clear(_ work: PendingGuestWork) { PendingGuestWork.clear(work, in: vmDirectory) }

    // MARK: guest commands

    /// Runs a command, called `what` in the error when it does not exit with 0. Throws too when the pass was cancelled
    /// meanwhile, so that the next one does the work again.
    private func run(_ what: String, _ argv: [String], as account: String? = nil, stdin: String? = nil, timeout: Double) async throws -> Results.ExecRun {
        let r = try await ops.execMaintenance(.init(vm: vmName, argv: argv, as: account, stdin: stdin, timeout: timeout))
        guard r.exited, r.code == 0 else {
            let output = r.tail.trimmingCharacters(in: .whitespacesAndNewlines)
            let end = r.exited ? "exited with \(r.code ?? -1)" : "did not finish"
            throw RPCError(code: RPCError.failed, message: "\(what) \(end)" + (output.isEmpty ? "" : ": " + output))
        }
        try Task.checkCancellation()
        return r
    }

    private func powershell(_ what: String, _ script: String, timeout: Double) async throws -> Results.ExecRun {
        try await run(what, ["powershell.exe", "-NoProfile", "-Command", script], timeout: timeout)
    }

    /// Writes `text` to `path` when it differs, as "system" or as the named guest user; nil removes a file glov wrote
    /// (one holding a placeholder).
    private func put(_ path: String, _ text: String?, as runAs: String, mode: String) async throws {
        let current = try await readGuestText(path)
        guard let text else {
            guard let current, current.contains("glov-secret:") else { return }
            _ = try await run("remove \(path)", ["rm", "-f", path], as: "system", timeout: 20)
            return
        }
        if current != text { try await writeGuestText(path, text, as: runAs, mode: mode) }
    }

    /// A guest text file, nil when it does not exist. Harness settings are small: one read.
    private func readGuestText(_ path: String) async throws -> String? {
        let guest = ops.client(vm: vmName)
        guard try await guest.fileStat(path).exists else { return nil }
        let chunk = try await guest.fileRead(path, offset: 0, length: 524_288)
        guard chunk.eof || chunk.data.count < 524_288 else { throw RPCError(code: RPCError.failed, message: "\(path) is too large") }
        return String(decoding: chunk.data, as: UTF8.self)
    }

    /// Replaces a guest file whole, written by `as` ("system" or "user") so a user's file stays the user's.
    /// `runAs` other than "system" or "user" names a guest account root writes as (`runuser`).
    private func writeGuestText(_ path: String, _ text: String, as runAs: String, mode: String? = nil) async throws {
        let script = #"set -e; mkdir -p "$(dirname "$1")"; cat > "$1.glov~"; if [ -n "$2" ]; then chmod "$2" "$1.glov~"; fi; mv -f "$1.glov~" "$1""#
        var argv = ["sh", "-c", script, "sh", path, mode ?? ""], account = runAs
        if !["system", "user"].contains(runAs) { argv = ["runuser", "-u", runAs, "--"] + argv; account = "system" }
        _ = try await run("write \(path)", argv, as: account, stdin: text, timeout: 20)
    }
}
