import Foundation
import IOKit.pwr_mgt
import Testing

@testable import GlovDaemon
@testable import GlovDaemonAPI
import GlovCore

/// glovd keeps the Mac from idle-sleeping only while a VM runs on AC power.
@Suite struct KeepAwakeTests {
    /// Counts assertions taken and released in place of IOKit.
    final class FakePower: @unchecked Sendable {
        private let lock = NSLock()
        private var _onAC = true
        private var next: IOPMAssertionID = 1
        private(set) var live: Set<IOPMAssertionID> = []
        var onAC: Bool {
            get { lock.withLock { _onAC } }
            set { lock.withLock { _onAC = newValue } }
        }
        func hold() -> IOPMAssertionID? {
            lock.withLock { defer { next += 1 }; live.insert(next); return next }
        }
        func release(_ id: IOPMAssertionID) { lock.withLock { _ = live.remove(id) } }
        var liveCount: Int { lock.withLock { live.count } }
    }

    func keepAwake(_ power: FakePower) -> KeepAwake {
        KeepAwake(onAC: { power.onAC }, hold: { power.hold() }, release: { power.release($0) })
    }

    @Test func holdsOneAssertionOnlyWhileAVMRunsOnAC() async {
        let power = FakePower()
        let keepAwake = keepAwake(power)

        await keepAwake.update(anyVMRunning: false)
        #expect(power.liveCount == 0, "no VM")

        await keepAwake.update(anyVMRunning: true)
        await keepAwake.update(anyVMRunning: true)
        #expect(power.liveCount == 1, "taken once, not again on the next tick")

        power.onAC = false
        await keepAwake.update(anyVMRunning: true)
        #expect(power.liveCount == 0, "released on battery")

        power.onAC = true
        await keepAwake.update(anyVMRunning: true)
        #expect(power.liveCount == 1, "taken again back on AC")

        await keepAwake.update(anyVMRunning: false)
        #expect(power.liveCount == 0, "released when the last VM stops")
    }

    @Test func neverHoldsOnBattery() async {
        let power = FakePower()
        power.onAC = false
        let keepAwake = keepAwake(power)
        await keepAwake.update(anyVMRunning: true)
        #expect(power.liveCount == 0)
        #expect(await !keepAwake.isHeld)
    }

    @Test func onlyZeroTurnsItOff() {
        #expect(KeepAwake.isEnabled(environment: [:]))
        #expect(KeepAwake.isEnabled(environment: ["GLOV_KEEP_AWAKE": "1"]))
        #expect(!KeepAwake.isEnabled(environment: ["GLOV_KEEP_AWAKE": "0"]))
    }

    @Test func aVMThatStopsByItselfCountsAsStopped() async throws {
        let home = GlovHome(path: try shortTempDir())
        defer { try? FileManager.default.removeItem(atPath: home.path) }
        let dispatcher = Dispatcher(home: home)
        #expect(await !dispatcher.anyVMRunning())

        let vm = FixtureMachine(config: VMConfig(name: "box", directory: home.directory(of: "box"), engine: .vz, firmwareCode: "", tpm: false))
        await dispatcher.attachMachineForTesting(vm)
        #expect(await dispatcher.anyVMRunning())

        await vm.stop(timeout: .seconds(1))  // not through the Dispatcher, like a guest shutting down
        #expect(await !dispatcher.anyVMRunning())
    }

    @Test func theLaunchAgentCarriesTheSettingFromTheInstallingShell() throws {
        let home = GlovHome(path: "/h/glov")
        func environment(_ env: [String: String], installed: Data? = nil) throws -> [String: String]? {
            let data = try LaunchAgent.plist(executable: "/g", home: home, environment: env, installed: installed)
            let plist = try #require(PropertyListSerialization.propertyList(from: data, format: nil) as? [String: Any])
            return plist["EnvironmentVariables"] as? [String: String]
        }
        #expect(try environment(["GLOV_KEEP_AWAKE": "0", "PATH": "/bin"]) == ["GLOV_KEEP_AWAKE": "0"])
        #expect(try environment(["PATH": "/bin"]) == nil)

        let off = try LaunchAgent.plist(executable: "/g", home: home, environment: ["GLOV_KEEP_AWAKE": "0"])
        #expect(try environment([:], installed: off) == ["GLOV_KEEP_AWAKE": "0"], "a reinstall from a plain shell keeps it")
        #expect(try environment(["GLOV_KEEP_AWAKE": "1"], installed: off) == ["GLOV_KEEP_AWAKE": "1"], "the shell's value wins")
    }

    @Test func theRealPowerSourceCanBeRead() {
        _ = KeepAwake.macIsOnAC()  // must not crash on a Mac with or without a battery
    }
}
