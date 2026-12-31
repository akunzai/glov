import Foundation

/// Runs a command to its end. For a child that needs a time limit, streaming or a life of its own, use `Process`.
public enum Subprocess {
    /// Where the child's stdout or stderr goes.
    public enum Stream {
        /// Into `Outcome`.
        case capture
        /// For stderr: into stdout's pipe, so `Outcome.output` has both in the order written.
        case withOutput
        /// The caller's own.
        case inherit
        case discard
        case file(FileHandle)
    }

    public struct Outcome: Sendable {
        /// The exit status, or the signal's number when a signal ended the child.
        public let status: Int32
        public let output: Data
        public let errors: Data
    }

    /// Blocks until the child exits and every captured pipe is closed, so a grandchild that holds one open is waited
    /// for too. Stdin is closed unless `inheritInput`. Throws Foundation's error when `executable` cannot be run.
    @available(*, noasync, message: "blocks a cooperative thread; call it through Blocking.run")
    public static func run(
        _ executable: String, _ arguments: [String], inheritInput: Bool = false, output: Stream = .capture, errors: Stream = .capture
    ) throws -> Outcome {
        let process = Process()
        process.executableURL = URL(fileURLWithPath: executable)
        process.arguments = arguments
        if !inheritInput { process.standardInput = FileHandle.nullDevice }
        let outputPipe = Pipe(), errorPipe = Pipe()
        func destination(_ stream: Stream, _ pipe: Pipe) -> Any? {
            switch stream {
            case .capture: pipe
            case .withOutput: outputPipe
            case .inherit: nil
            case .discard: FileHandle.nullDevice
            case .file(let handle): handle
            }
        }
        if let target = destination(output, outputPipe) { process.standardOutput = target }
        if let target = destination(errors, errorPipe) { process.standardError = target }
        // Not waitUntilExit, which spins a run loop and can miss the exit when other threads spawn processes too.
        let exited = DispatchSemaphore(value: 0)
        process.terminationHandler = { _ in exited.signal() }
        try process.run()
        // Both pipes at once: one left unread fills and stalls the child. A thread of its own, not a global queue,
        // which can run out of threads when many commands run.
        nonisolated(unsafe) var capturedErrors = Data()
        let errorsRead = DispatchSemaphore(value: 0)
        if case .capture = errors {
            let handle = errorPipe.fileHandleForReading
            Thread.detachNewThread {
                capturedErrors = handle.readDataToEndOfFile()
                errorsRead.signal()
            }
        } else {
            errorsRead.signal()
        }
        var captured = Data()
        if case .capture = output { captured = outputPipe.fileHandleForReading.readDataToEndOfFile() }
        errorsRead.wait()
        exited.wait()
        return Outcome(status: process.terminationStatus, output: captured, errors: capturedErrors)
    }
}
