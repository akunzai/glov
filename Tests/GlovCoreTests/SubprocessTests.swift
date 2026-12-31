import Foundation
import Synchronization
import Testing

@testable import GlovCore

@Suite struct SubprocessTests {
    /// A perl one-liner that SIGALRM ends after 20 seconds, so a runner that stops reading fails instead of hanging.
    private func perl(_ script: String) async throws -> Subprocess.Outcome {
        try await Blocking.run { try Subprocess.run("/usr/bin/perl", ["-e", "alarm 20; " + script]) }
    }

    private func sh(
        _ script: String, output: Subprocess.Stream = .capture, errors: Subprocess.Stream = .capture
    ) async throws -> Subprocess.Outcome {
        nonisolated(unsafe) let (output, errors) = (output, errors)
        return try await Blocking.run { try Subprocess.run("/bin/sh", ["-c", script], output: output, errors: errors) }
    }

    @Test func aChildThatFillsStderrBeforeStdoutEnds() async throws {
        let r = try await perl("print STDERR 'e' x 1048576; print 'o' x 1048576")
        #expect(r.status == 0)
        #expect(r.output.count == 1_048_576)
        #expect(r.errors.count == 1_048_576)
    }

    @Test func aFailingChildHasItsStatusAndBothStreams() async throws {
        let r = try await sh("echo out; echo err >&2; exit 3")
        #expect(r.status == 3)
        #expect(String(decoding: r.output, as: UTF8.self) == "out\n")
        #expect(String(decoding: r.errors, as: UTF8.self) == "err\n")
    }

    @Test func aChildEndedByASignalHasTheSignalAsItsStatus() async throws {
        #expect(try await sh("kill -KILL $$").status == SIGKILL)
    }

    @Test func aMergedStreamKeepsTheOrderWritten() async throws {
        let r = try await sh("echo one; echo two >&2; echo three", errors: .withOutput)
        #expect(String(decoding: r.output, as: UTF8.self) == "one\ntwo\nthree\n")
        #expect(r.errors.isEmpty)
    }

    @Test func stderrGoesToAFileWhenAskedAndStdoutCanBeDropped() async throws {
        let path = NSTemporaryDirectory() + "subprocess-" + UUID().uuidString
        #expect(FileManager.default.createFile(atPath: path, contents: nil))
        defer { try? FileManager.default.removeItem(atPath: path) }
        let r = try await sh("echo out; echo err >&2", output: .discard, errors: .file(try FileHandle(forWritingTo: URL(fileURLWithPath: path))))
        #expect(r.output.isEmpty && r.errors.isEmpty)
        #expect(try String(contentsOfFile: path, encoding: .utf8) == "err\n")
    }

    @Test func stdinIsClosedByDefault() async throws {
        #expect(try await sh("cat").output.isEmpty)
    }

    @Test func aMissingExecutableThrows() async {
        await #expect(throws: CocoaError.self) {
            try await Blocking.run { _ = try Subprocess.run("/nonexistent/tool", []) }
        }
    }

    @Test func aGrandchildHoldingThePipeIsWaitedFor() async throws {
        let r = try await sh("(sleep 0.3; echo late) & echo early")
        #expect(String(decoding: r.output, as: UTF8.self) == "early\nlate\n")
    }

    @Test func runsFromManyThreadsAllEnd() async throws {
        let failed = try await Blocking.run { () throws -> Int in
            let group = DispatchGroup()
            let failures = Mutex(0)
            for _ in 0..<8 {
                group.enter()
                Thread.detachNewThread {
                    defer { group.leave() }
                    for i in 0..<25 {
                        let r = try? Subprocess.run("/bin/sh", ["-c", "echo \(i); echo \(i) >&2"])
                        if r?.status != 0 || r?.output != r?.errors { failures.withLock { $0 += 1 } }
                    }
                }
            }
            try #require(group.wait(timeout: .now() + 60) == .success, "a run never ended")
            return failures.withLock { $0 }
        }
        #expect(failed == 0)
    }
}
