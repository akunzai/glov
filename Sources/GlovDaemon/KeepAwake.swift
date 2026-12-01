import Foundation
import GlovCore
import IOKit.ps
import IOKit.pwr_mgt

/// Keeps the Mac from idle-sleeping while a VM runs on AC power, like `caffeinate -i`. A loaded Mac that idle-sleeps
/// hot can loop in Thermal Emergency Sleep: each network dark wake resumes the VMs at full load before it has cooled.
/// Display sleep and lid-close sleep are unaffected; on battery nothing is held. `GLOV_KEEP_AWAKE=0` turns it off.
/// IOKit releases the assertion when the process exits, so a crash leaves none behind.
public actor KeepAwake {
    public static let environmentKey = "GLOV_KEEP_AWAKE"
    static let assertionName = "glov: VM running on AC power"

    public static func isEnabled(environment: [String: String] = ProcessInfo.processInfo.environment) -> Bool {
        environment[environmentKey] != "0"
    }

    private let onAC: @Sendable () -> Bool
    private let hold: @Sendable () -> IOPMAssertionID?
    private let release: @Sendable (IOPMAssertionID) -> Void
    private var held: IOPMAssertionID?

    public init() {
        self.init(onAC: KeepAwake.macIsOnAC, hold: KeepAwake.createAssertion, release: { IOPMAssertionRelease($0) })
    }

    init(
        onAC: @escaping @Sendable () -> Bool, hold: @escaping @Sendable () -> IOPMAssertionID?,
        release: @escaping @Sendable (IOPMAssertionID) -> Void
    ) {
        self.onAC = onAC
        self.hold = hold
        self.release = release
    }

    public var isHeld: Bool { held != nil }

    /// Takes or releases the assertion; called on a timer, so it also follows AC/battery changes and VMs that stop by themselves.
    public func update(anyVMRunning: Bool) {
        let want = anyVMRunning && onAC()
        if want, held == nil {
            held = hold()
            if held != nil { DaemonLog.write("keeping the Mac awake: a VM runs on AC power") }
        } else if !want, let id = held {
            release(id)
            held = nil
            DaemonLog.write("no longer keeping the Mac awake")
        }
    }

    /// A Mac without a battery, or one whose power source cannot be read, counts as on AC.
    static func macIsOnAC() -> Bool {
        guard let info = IOPSCopyPowerSourcesInfo()?.takeRetainedValue(),
            let type = IOPSGetProvidingPowerSourceType(info)?.takeUnretainedValue()
        else { return true }
        return (type as String) == kIOPMACPowerKey
    }

    static func createAssertion() -> IOPMAssertionID? {
        var id = IOPMAssertionID(0)
        let result = IOPMAssertionCreateWithName(
            kIOPMAssertPreventUserIdleSystemSleep as CFString, IOPMAssertionLevel(kIOPMAssertionLevelOn),
            assertionName as CFString, &id)
        guard result == kIOReturnSuccess else {
            DaemonLog.write("cannot keep the Mac awake: IOPMAssertionCreateWithName returned \(result)")
            return nil
        }
        return id
    }
}
