import Foundation
import Synchronization
import Testing

@testable import GlovCore

@Suite struct UnixSocketTests {
    /// On macOS a thread blocked in `read` on a unix socket can miss the peer's `shutdown` from another thread
    /// (about once in ten thousand). Each worker reads one end of a fresh socket pair to EOF while its own writer thread
    /// writes a few bytes to the other end and shuts it down; with a plain `read` some reader sleeps for good.
    @Test func aReaderSeesEOFAfterThePeersShutdownEveryTime() async {
        let workers = 8, iterations = 25_000
        let finished = DispatchGroup()
        let missed = Mutex<Int>(0)
        for _ in 0..<workers {
            finished.enter()
            Thread.detachNewThread {
                defer { finished.leave() }
                let go = DispatchSemaphore(value: 0), wrote = DispatchSemaphore(value: 0)
                // Handed between the two threads through `go`, which orders the accesses.
                final class Turn: @unchecked Sendable { var peer: Int32 = -1; var stop = false }
                let turn = Turn()
                Thread.detachNewThread {
                    while true {
                        go.wait()
                        if turn.stop { return }
                        _ = write(turn.peer, "HTTP/1.1 200 OK\r\n\r\n", 19)
                        shutdown(turn.peer, SHUT_WR)
                        wrote.signal()
                    }
                }
                var buffer = [UInt8](repeating: 0, count: 4096)
                for _ in 0..<iterations {
                    var pair: [Int32] = [0, 0]
                    guard socketpair(AF_UNIX, SOCK_STREAM, 0, &pair) == 0 else { Issue.record("socketpair: \(errno)"); break }
                    turn.peer = pair[1]
                    go.signal()
                    var total = 0
                    while case let n = buffer.withUnsafeMutableBytes({ UnixSocket.readWhenReadable(pair[0], $0) }), n > 0 { total += n }
                    if total != 19 { missed.withLock { $0 += 1 } }
                    wrote.wait()
                    close(pair[0]); close(pair[1])
                }
                turn.stop = true
                go.signal()
            }
        }
        let result = await Blocking.run { finished.wait(timeout: .now() + 30) }
        #expect(result == .success, "a reader never saw EOF after its peer's shutdown")
        #expect(missed.withLock { $0 } == 0)
    }

    /// A read with a timeout gives up as `SO_RCVTIMEO` did (-1, EAGAIN) when nothing comes, and reads what is there.
    @Test(.timeLimit(.minutes(1))) func aReadWithATimeoutGivesUpOrReadsWhatIsThere() async {
        let (timedOut, error, read) = await Blocking.run { () -> (Int, Int32, [UInt8]) in
            var pair: [Int32] = [0, 0]
            socketpair(AF_UNIX, SOCK_STREAM, 0, &pair)
            defer { close(pair[0]); close(pair[1]) }
            var buffer = [UInt8](repeating: 0, count: 8)
            let timedOut = buffer.withUnsafeMutableBytes { UnixSocket.readWhenReadable(pair[0], $0, timeout: .milliseconds(20)) }
            let error = errno
            _ = write(pair[1], "hi", 2)
            let n = buffer.withUnsafeMutableBytes { UnixSocket.readWhenReadable(pair[0], $0, timeout: .seconds(30)) }
            return (timedOut, error, Array(buffer.prefix(max(n, 0))))
        }
        #expect(timedOut == -1 && error == EAGAIN)
        #expect(read == Array("hi".utf8))
    }

    /// Any socket's peer may end with `shutdown`, and a plain `read` on it can then hang for good: a lost EOF once left
    /// the Guest Service channel "ready" with every write failing. So every `read(` in the sources is the helper's own,
    /// or is marked `// not a socket` (a file, the terminal).
    @Test func socketsAreReadThroughReadWhenReadable() async throws {
        let sources = URL(fileURLWithPath: #filePath).deletingLastPathComponent().deletingLastPathComponent().deletingLastPathComponent()
            .appendingPathComponent("Sources")
        // Scanning every source takes a while; off the cooperative pool, like any long blocking work in a test.
        let offenders = try await Blocking.run { () throws -> [String] in
            let plainRead = try Regex(#"(^|[^A-Za-z_.])((Darwin|Foundation)\.)?read\("#)
            var offenders: [String] = []
            for case let file as URL in FileManager.default.enumerator(at: sources, includingPropertiesForKeys: nil)! where file.pathExtension == "swift" {
                for (i, line) in try String(contentsOf: file, encoding: .utf8).split(separator: "\n", omittingEmptySubsequences: false).enumerated()
                where line.contains(plainRead) && !line.contains("// not a socket") && !line.contains("// the socket read")
                    && !line.contains("func read(") && !line.trimmingCharacters(in: .whitespaces).hasPrefix("//") {
                    offenders.append("\(file.lastPathComponent):\(i + 1)")
                }
            }
            return offenders
        }
        #expect(offenders.isEmpty, "read sockets with UnixSocket.readWhenReadable, or mark a file's read // not a socket: \(offenders)")
    }
}
