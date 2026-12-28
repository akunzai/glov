/// A state the host wants a guest to hold (GLOSSARY: Guest setting), in the order a session applies them: secrets before
/// the harnesses that use them, and the egress proxy before whatever goes out through it.
enum GuestSetting: Sendable, Equatable, CaseIterable {
    case tmpfsSecrets
    case harnessMode
    case gitSignIns
    case trust

    case egressProxy
    case partitionResize
    case dns
    case ssh
    case passwordNeverExpires
    case hostPointer

    /// The guests that have it, by `guest.info`'s `os`.
    var guestOS: String {
        switch self {
        case .tmpfsSecrets, .harnessMode, .gitSignIns, .trust: "linux"
        case .egressProxy, .partitionResize, .dns, .ssh, .passwordNeverExpires, .hostPointer: "windows"
        }
    }

    /// Part of setting Windows up: left alone until its install ended, and applied after a change only while the Guest
    /// Service answers, since markers or vm.json carry it to the next session anyway. The others are tried whenever the
    /// Guest Service runs, so the caller hears of a secret it could not take out of the guest.
    var isWindowsSetup: Bool { guestOS == "windows" }
}
