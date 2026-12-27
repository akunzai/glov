import Foundation
import GlovCore
import GlovDaemonAPI

/// The timing of a Windows install, all in one place.
public struct InstallTiming: Sendable {
    /// From QEMU's start to typing the installer's boot line, blind. With the install drives attached, EDK2 first offers
    /// the CD ("Press any key to boot from CD or DVD" about 7 s after start), lets it time out, counts down for
    /// startup.nsh and leaves the UEFI shell prompt idle about 15 s after start (measured on an M-series Mac). A key
    /// sent earlier is lost, or, during the countdown, eaten by it; keys sent later wait at the prompt. So this is twice
    /// the measured time, for a busy host.
    public var bootDelay: Duration
    /// From the boot line's Enter to the key for "Press any key to boot from CD or DVD", which waits about 5 s.
    public var cdKeyDelay: Duration
    /// The install fails unless it finishes within this long of the first start. A full install takes 10 to 15 minutes.
    public var timeout: Duration
    /// How often the daemon checks whether the install has finished.
    public var poll: Duration

    public init(bootDelay: Duration, cdKeyDelay: Duration, timeout: Duration, poll: Duration) {
        self.bootDelay = bootDelay
        self.cdKeyDelay = cdKeyDelay
        self.timeout = timeout
        self.poll = poll
    }

    public static let windows = InstallTiming(bootDelay: .seconds(30), cdKeyDelay: .milliseconds(1500), timeout: .seconds(3600), poll: .seconds(2))
}

/// The rules of the install `glov vm create` prepared (`WindowsInstallRun` runs it): boot the installer from the UEFI shell, then wait until the Guest Service
/// answers and the first-logon `setup.ps1` has finished.
enum WindowsInstall {
    enum Step: Equatable {
        case type(String)
        case key(String)
        case pause(Duration)
    }

    enum PollResult: Equatable {
        case pending
        case finished
        case failed(String)
    }

    enum Outcome: Equatable {
        case finished
        case failed(String)
        case timedOut
        /// The VM stopped first.
        case stopped
        /// The watch was cancelled (a new watch replaced it); the install's state is left as it is.
        case cancelled
    }

    /// EDK2 maps the install ISO (the first USB drive) as fs0. Its loader then asks for a key to boot from the CD.
    static func bootSteps(_ timing: InstallTiming) -> [Step] {
        [.pause(timing.bootDelay), .type(#"fs0:\efi\boot\bootaa64.efi"#), .key("enter"), .pause(timing.cdKeyDelay), .key("space")]
    }

    /// Runs the install's host side: on the first start (`typeBoot`) the boot steps, then a poll until `poll` finishes or fails.
    /// A failed step is reported and the wait goes on: the installer can still be booted by hand (screenshot, type, key).
    static func watch(
        started: Date, timing: InstallTiming, typeBoot: Bool, clock: any GlovClock = .system,
        send: @Sendable (Step) async throws -> Void, isRunning: @Sendable () async -> Bool, poll: @Sendable () async -> PollResult,
        log: @Sendable (String) -> Void
    ) async -> Outcome {
        let deadline = started.addingTimeInterval(Double(timing.timeout.components.seconds) + Double(timing.timeout.components.attoseconds) / 1e18)
        if typeBoot {
            for step in bootSteps(timing) {
                if Task.isCancelled { return .cancelled }
                guard await isRunning() else { return .stopped }
                do {
                    if case .pause(let d) = step { try await clock.sleep(for: d) } else { try await send(step) }
                } catch {
                    if Task.isCancelled || error is CancellationError { return .cancelled }
                    log("typing the installer's boot line failed: \(error)")
                    break
                }
            }
        }
        while true {
            if Task.isCancelled { return .cancelled }
            guard await isRunning() else { return .stopped }
            switch await poll() {
            case .finished: return .finished
            case .failed(let reason): return .failed(reason)
            case .pending: break
            }
            if clock.date >= deadline { return .timedOut }
            do { try await clock.sleep(for: timing.poll) } catch { return .cancelled }
        }
    }

    /// Decodes a guest text chunk (UTF-8, UTF-8 with BOM, or UTF-16LE with BOM), optionally dropping a partial leading line.
    static func decodeGuestText(_ data: Data, dropPartialFirstLine: Bool = false) -> String {
        var text: String
        if data.starts(with: [0xFF, 0xFE]) {
            text = String(data: data.dropFirst(2), encoding: .utf16LittleEndian) ?? String(decoding: data.dropFirst(2), as: UTF8.self)
        } else if data.starts(with: [0xEF, 0xBB, 0xBF]) {
            text = String(decoding: data.dropFirst(3), as: UTF8.self)
        } else {
            text = String(decoding: data, as: UTF8.self)
        }
        if dropPartialFirstLine, let nl = text.firstIndex(of: "\n") {
            text = String(text[text.index(after: nl)...])
        }
        return text
    }

    /// Returns the non-empty tail of a setup transcript, capped to `maxLines` lines and `maxChars` characters.
    static func logTail(_ text: String, maxLines: Int = 20, maxChars: Int = 2000) -> String? {
        let normalized = text.replacingOccurrences(of: "\r\n", with: "\n").replacingOccurrences(of: "\r", with: "\n")
        var lines = normalized.split(separator: "\n", omittingEmptySubsequences: false).map(String.init)
        while let first = lines.first, first.trimmingCharacters(in: .whitespaces).isEmpty { lines.removeFirst() }
        while let last = lines.last, last.trimmingCharacters(in: .whitespaces).isEmpty { lines.removeLast() }
        guard !lines.isEmpty else { return nil }
        var joined = lines.suffix(maxLines).joined(separator: "\n")
        if joined.count > maxChars {
            var tail = String(joined.suffix(maxChars))
            if let nl = tail.firstIndex(of: "\n") {
                tail = String(tail[tail.index(after: nl)...])
            }
            joined = tail
        }
        let trimmed = joined.trimmingCharacters(in: .whitespacesAndNewlines)
        return trimmed.isEmpty ? nil : trimmed
    }

    /// Formats the failure reason from `C:\glov-setup.failed` and the tail of `C:\glov-setup.log`.
    static func formatSetupFailure(marker: String?, logTail log: String?) -> String {
        let cause = marker?.trimmingCharacters(in: .whitespacesAndNewlines) ?? ""
        var out = cause.isEmpty ? "setup.ps1 failed" : "setup.ps1 failed at \(cause)"
        if let tail = log.flatMap({ logTail($0) }) {
            let indented = tail.split(separator: "\n", omittingEmptySubsequences: false).map { "    " + $0 }.joined(separator: "\n")
            out += "\n  \(WindowsAssets.setupLogPath) (tail):\n\(indented)"
        }
        return out
    }

    /// Formats the install timeout reason, attaching the tail of `C:\glov-setup.log` when readable.
    static func formatTimeoutFailure(minutes: Int, logTail log: String?) -> String {
        var out = "the Guest Service and setup.ps1 were not done within \(minutes) minutes"
        if let tail = log.flatMap({ logTail($0) }) {
            let indented = tail.split(separator: "\n", omittingEmptySubsequences: false).map { "    " + $0 }.joined(separator: "\n")
            out += "\n  \(WindowsAssets.setupLogPath) (tail):\n\(indented)"
        }
        return out
    }

    /// Where a running install is, from what the host sees: the boot line not typed yet, Setup running until the Guest
    /// Service first answers (Setup installs it), then the first sign-in's setup script until it leaves its marker.
    static func progress(started: Date, now: Date, timing: InstallTiming, guestReady: Bool) -> Results.InstallProgress {
        let elapsed = max(0, Int(now.timeIntervalSince(started)))
        let booting = Int((timing.bootDelay + timing.cdKeyDelay).components.seconds) + 1
        let phase = guestReady ? "first sign-in and setup script" : elapsed < booting ? "booting the installer" : "Windows Setup"
        return .init(phase: phase, elapsedSeconds: elapsed, limitSeconds: Int(timing.timeout.components.seconds))
    }

    /// What `vm status` reports for a VM, from whether it runs and its install.
    static func state(running: Bool, install: VMConfig.Install?) -> String {
        guard let install else { return running ? "running" : "stopped" }
        if install.failure != nil { return "install-failed" }
        if running { return "installing" }
        return install.started == nil ? "stopped" : "install-failed"
    }

    /// The refusal of what a VM cannot do before Windows is installed in it, or nil when it is (or has no install).
    static func unfinished(_ config: VMConfig) -> RPCError? {
        guard let install = config.install else { return nil }
        // Whether it still goes on takes knowing whether the VM runs, which vm status says.
        let then = install.failure == nil
            ? "see glov vm status \(config.name)" : "it failed: delete the VM (glov vm delete \(config.name)) and create it again"
        return RPCError(code: RPCError.failed, message: "VM \(config.name) has an unfinished Windows install: \(then)")
    }

    static func requireFinished(_ config: VMConfig) throws {
        if let refusal = unfinished(config) { throw refusal }
    }

    /// Why the next start must not boot the installer again, or nil when it may.
    static func refusal(_ name: String, _ install: VMConfig.Install?) -> String? {
        guard let install, install.started != nil || install.failure != nil else { return nil }
        let why = install.failure ?? "was interrupted"
        return "the Windows install of VM \(name) \(install.failure == nil ? why : "failed: " + why); an install is not resumed: delete the VM (glov vm delete \(name)) and create it again"
    }
}
