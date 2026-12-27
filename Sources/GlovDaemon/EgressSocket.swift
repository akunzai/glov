import Foundation
import GlovCore
import Synchronization

/// The egress proxies of isolated QEMU VMs. QEMU's user network is `restrict`ed there, and hands each guest connection to
/// `VMConfig.guestProxy` to a process it spawns on the VM's `egressSocketPath` (`VMConfig.qemuArguments`). The VM outlives
/// the daemon, so a proxy starts when its VM starts and again when the daemon attaches to it.
final class EgressSockets: Sendable {
    private let listeners = Mutex<[String: UnixSocket.Listener]>([:])

    /// Serves `config`'s VM with `gate`, or stops serving it with nil. The socket is only the user's (mode 0600).
    func serve(_ config: VMConfig, _ gate: EgressGate?) throws {
        try listeners.withLock { listeners in
            listeners.removeValue(forKey: config.name)?.stop()
            unlink(config.egressSocketPath)
            guard let gate else { return }
            let listener = UnixSocket.Listener(fd: try UnixSocket.listen(path: config.egressSocketPath))
            let path = config.egressSocketPath
            listener.start { fd in
                let relay = Self.peer(fd)
                gate.accept(fd) { if let relay { Self.end(relay, path) } }
            }
            listeners[config.name] = listener
        }
    }

    /// The process at the other end of `fd`.
    private static func peer(_ fd: Int32) -> pid_t? {
        var pid: pid_t = 0
        var size = socklen_t(MemoryLayout<pid_t>.size)
        return getsockopt(fd, SOL_LOCAL, LOCAL_PEERPID, &pid, &size) == 0 && pid > 0 ? pid : nil
    }

    /// Returns once the relay process `pid` is gone. A guest that stops reading keeps it blocked after its connection
    /// here ended, so it holds its place under the gate's limit until then, and is killed after `grace`.
    static func end(_ pid: pid_t, _ path: String, grace: Duration = .seconds(30)) {
        // By its arguments: the number may belong to another process by now.
        func alive() -> Bool { VirtualMachine.processArguments(pid)?.arguments == VMConfig.egressRelay(path) }
        let deadline = ContinuousClock.now + grace
        while alive() {
            if ContinuousClock.now > deadline { kill(pid, SIGKILL); return }
            usleep(100_000)
        }
    }
}
