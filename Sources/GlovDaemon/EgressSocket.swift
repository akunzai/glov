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
            listener.start(gate.accept)
            listeners[config.name] = listener
        }
    }
}
