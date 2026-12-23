import Foundation
import Testing

@testable import GlovCore

@Suite struct TestHygieneTests {
    /// Swift Testing runs every test on the cooperative pool, and Foundation's `waitUntilExit()` both holds a pool
    /// thread until the child exits and spins a run loop that can miss child exits when other threads spawn processes
    /// concurrently (even right after `terminate()`). In the strict pass (`LIBDISPATCH_COOPERATIVE_POOL_STRICT`), that
    /// stalls the entire suite. Wait with `runToExit` or `terminationHandler` + `AsyncStream` instead.
    @Test func testsWaitForChildProcessesWithoutBlockingThePool() async throws {
        let tests = URL(fileURLWithPath: #filePath).deletingLastPathComponent().deletingLastPathComponent()
        let offenders = try await Blocking.run { () throws -> [String] in
            let wait = "waitUntil" + "Exit()"  // split, so this file does not match itself
            var offenders: [String] = []
            for case let file as URL in FileManager.default.enumerator(at: tests, includingPropertiesForKeys: nil)! where file.pathExtension == "swift" {
                let lines = try String(contentsOf: file, encoding: .utf8).split(separator: "\n", omittingEmptySubsequences: false)
                for (i, line) in lines.enumerated() where line.contains(wait) && !line.trimmingCharacters(in: .whitespaces).hasPrefix("//") {
                    offenders.append("\(file.lastPathComponent):\(i + 1)")
                }
            }
            return offenders
        }
        #expect(offenders.isEmpty, "wait with runToExit or terminationHandler, not waitUntilExit: \(offenders)")
    }

    /// A child that exits without reading its input leaves a pipe with no reader, and a write to it raises SIGPIPE, which
    /// kills the whole test process before the write can fail with EPIPE. `writerToChild` turns the signal off.
    @Test func aWriteToAChildThatIsGoneFailsInsteadOfKillingTheTests() async throws {
        let pipe = Pipe()
        try pipe.fileHandleForReading.close()
        let toChild = pipe.writerToChild
        await #expect(throws: (any Error).self) { try await Blocking.run { try toChild.write(contentsOf: Data("x".utf8)) } }
    }

    @Test func testsWriteToChildProcessesThroughWriterToChild() async throws {
        let tests = URL(fileURLWithPath: #filePath).deletingLastPathComponent().deletingLastPathComponent()
        let offenders = try await Blocking.run { () throws -> [String] in
            let writer = "fileHandle" + "ForWriting"  // split, so this file does not match itself
            var offenders: [String] = []
            for case let file as URL in FileManager.default.enumerator(at: tests, includingPropertiesForKeys: nil)!
            where file.pathExtension == "swift" && file.lastPathComponent != "TestSupport.swift" {
                let lines = try String(contentsOf: file, encoding: .utf8).split(separator: "\n", omittingEmptySubsequences: false)
                for (i, line) in lines.enumerated() where line.contains(writer) { offenders.append("\(file.lastPathComponent):\(i + 1)") }
            }
            return offenders
        }
        #expect(offenders.isEmpty, "write to a child through Pipe.writerToChild: \(offenders)")
    }
}
