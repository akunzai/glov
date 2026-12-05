import Foundation

/// Where a timing-dependent module reads the time and waits: real time in the daemon, a clock a test advances by hand
/// in tests. Durations are measured on `now`, which never jumps; `date` is the wall-clock time for what must outlive
/// the process (vm.json timestamps) or be told to a guest.
public protocol GlovClock: Sendable {
    var now: ContinuousClock.Instant { get }
    var date: Date { get }
    /// Returns at `deadline`, or throws `CancellationError` once the task is cancelled.
    func sleep(until deadline: ContinuousClock.Instant) async throws
}

extension GlovClock {
    /// Returns after `duration`, or throws `CancellationError` once the task is cancelled.
    public func sleep(for duration: Duration) async throws { try await sleep(until: now + duration) }
}

/// Real time.
public struct SystemClock: GlovClock {
    public init() {}
    public var now: ContinuousClock.Instant { .now }
    public var date: Date { Date() }
    public func sleep(until deadline: ContinuousClock.Instant) async throws { try await Task.sleep(until: deadline, clock: .continuous) }
}

extension GlovClock where Self == SystemClock {
    /// Real time.
    public static var system: SystemClock { SystemClock() }
}
