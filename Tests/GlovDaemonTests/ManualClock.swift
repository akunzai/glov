import Foundation
import GlovCore
import Testing

/// A clock that moves only when a test advances it, so a test never races real time on a loaded runner. Wait with
/// `sleepers(atLeast:)` until the code under test is sleeping, then `advance(by:)` past its deadline.
final class ManualClock: GlovClock, @unchecked Sendable {
    private struct Sleeper {
        let deadline: ContinuousClock.Instant
        let continuation: CheckedContinuation<Void, any Error>
    }

    private let lock = NSLock()
    private let start = ContinuousClock.now
    private let startDate: Date
    private var offset = Duration.zero
    private var sleepers: [UUID: Sleeper] = [:]

    init(date: Date = Date(timeIntervalSince1970: 1_000_000_000)) { startDate = date }

    var now: ContinuousClock.Instant { lock.withLock { start + offset } }
    var date: Date { lock.withLock { startDate + offset / .seconds(1) } }

    /// How many tasks are sleeping on this clock now.
    var sleeping: Int { lock.withLock { sleepers.count } }

    func sleep(until deadline: ContinuousClock.Instant) async throws {
        let id = UUID()
        try await withTaskCancellationHandler {
            try await withCheckedThrowingContinuation { (continuation: CheckedContinuation<Void, any Error>) in
                let due = lock.withLock { () -> Bool in
                    // Cancelled before it could be woken: onCancel found nothing to resume.
                    if Task.isCancelled || deadline <= start + offset { return true }
                    sleepers[id] = Sleeper(deadline: deadline, continuation: continuation)
                    return false
                }
                if due { Task.isCancelled ? continuation.resume(throwing: CancellationError()) : continuation.resume() }
            }
        } onCancel: {
            lock.withLock { sleepers.removeValue(forKey: id) }?.continuation.resume(throwing: CancellationError())
        }
    }

    /// Moves time on by `duration` and wakes every sleeper whose deadline it reaches.
    func advance(by duration: Duration) {
        let due = lock.withLock { () -> [Sleeper] in
            offset += duration
            let now = start + offset
            let due = sleepers.filter { $0.value.deadline <= now }
            for id in due.keys { sleepers[id] = nil }
            return due.values.sorted { $0.deadline < $1.deadline }
        }
        for sleeper in due { sleeper.continuation.resume() }
    }

    /// Moves time on to the earliest deadline any task sleeps until, and wakes the tasks due then.
    func advanceToNextDeadline() {
        let next = lock.withLock { sleepers.values.map(\.deadline).min() }
        guard let next else { return }
        let step = next - now
        advance(by: step > .zero ? step : .zero)
    }

    /// Waits for a task to sleep, then moves time on to its deadline; `count` times. For code that sleeps in steps.
    func runSleeps(_ count: Int) async {
        for _ in 0..<count {
            await sleepers(atLeast: 1)
            advanceToNextDeadline()
        }
    }

    /// Moves time on to the next deadline whenever a task sleeps, until `condition` holds. Only for a clock nothing else
    /// races: every sleeper on it belongs to the code the test drives.
    func pump(until condition: () async -> Bool) async {
        await eventually {
            if await condition() { return true }
            advanceToNextDeadline()
            return false
        }
    }

    /// Waits (in real time, generously) until at least `count` tasks sleep on this clock.
    func sleepers(atLeast count: Int, _ comment: Comment = "the code under test never slept") async {
        await eventually(comment, within: 60) { sleeping >= count }
    }
}
