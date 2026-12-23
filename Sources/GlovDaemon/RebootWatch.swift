import Foundation
import GlovCore

/// What the Mac sees of a guest that restarts itself, for the error of a `vm.reboot` that timed out: whether the machine
/// was reset since the watch began, and how busy its process is. The Guest Service can tell neither, as it is gone.
final class RebootWatch: @unchecked Sendable {
    private let lock = NSLock()
    private var lastReset: ContinuousClock.Instant?
    private var firstUsage: (cpuSeconds: Double, at: ContinuousClock.Instant)?
    private var task: Task<Void, Never>?
    private let watching: Bool
    private let pid: Int32?
    private let cpus: Int

    /// Begin it before asking the guest to restart: resets from before do not count.
    init(_ machine: any Machine, log: @escaping @Sendable (String) -> Void) async {
        pid = await machine.processID
        cpus = machine.config.cpus
        let resets = try? await (machine as? any ResetReporting)?.resets()
        watching = resets != nil
        guard let resets else { return }
        task = Task { [weak self] in
            for await _ in resets {
                guard let self else { return }
                self.lock.withLock { self.lastReset = .now }
                log("the guest reset the machine while rebooting")
            }
        }
    }

    deinit { task?.cancel() }

    /// Takes the first of the two CPU samples; later calls do nothing. Call it a second or so before `summary`.
    func sampleCPU() {
        lock.withLock {
            guard firstUsage == nil, let pid, let usage = MacResources.usage(of: pid) else { return }
            firstUsage = (usage.cpuSeconds, .now)
        }
    }

    /// For the timeout's error; nil when nothing is known.
    func summary() -> String? {
        let (reset, first) = lock.withLock { (lastReset, firstUsage) }
        var percent: Double?
        if let first, let pid, let usage = MacResources.usage(of: pid) {
            let seconds = (ContinuousClock.now - first.at) / .seconds(1)
            if seconds > 0 { percent = max(0, usage.cpuSeconds - first.cpuSeconds) / seconds * 100 }
        }
        return Self.describe(watching: watching, sinceReset: reset.map { .now - $0 }, cpuPercent: percent, cpus: cpus)
    }

    static func describe(watching: Bool, sinceReset: Duration?, cpuPercent: Double?, cpus: Int) -> String? {
        var parts: [String] = []
        if let sinceReset {
            parts.append("the machine was reset \(sinceReset.components.seconds) s ago, so Windows shut down and the new boot has not finished")
        } else if watching {
            parts.append("the machine has not been reset since the restart was requested, so Windows has not finished shutting down")
        }
        if let cpuPercent { parts.append("the VM uses \(String(format: "%.0f", cpuPercent))% CPU, where 100% is one busy vCPU of \(cpus)") }
        return parts.isEmpty ? nil : parts.joined(separator: "; ")
    }
}
