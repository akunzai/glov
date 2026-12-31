import Foundation
import Testing
@testable import GlovCore
@testable import GlovDaemon
@testable import GlovDaemonAPI

/// A QEMU that runs but does not answer, or that glovd is not connected to.
@Suite(.timeLimit(.minutes(2))) struct HungQEMUTests {
    /// VM "w", whose QEMU a daemon before this one left running.
    private final class Fixture: Sendable {
        let home: GlovHome
        let dispatcher: Dispatcher
        let runtime: VMRuntime
        let qemu: FakeQEMU

        init(_ behavior: FakeQEMU.Behavior, attachTimeout: Duration? = nil) async throws {
            let home = GlovHome(path: try shortTempDir())
            try Data(count: 4096).write(to: URL(fileURLWithPath: home.path + "/code.fd"))
            var vm = VMConfig(name: "w", directory: home.directory(of: "w"), firmwareCode: home.path + "/code.fd", tpm: false)
            vm.disk = home.path + "/disk.qcow2"
            try home.create(vm)
            let config = try home.loadConfig("w")
            qemu = try await FakeQEMU(dir: home.path, qmpSocket: config.qmpSocketPath, behavior)
            try "\(qemu.pid)\n".write(toFile: config.pidFilePath, atomically: true, encoding: .utf8)
            var engine = QEMUEngine(home: home, secrets: SecretBroker(home: home, values: MemoryValues()))
            if let attachTimeout { engine.attachTimeout = attachTimeout }
            dispatcher = Dispatcher(home: home, engines: [.qemu: engine])
            runtime = VMRuntime(name: "w", host: .init(
                home: home, engine: { [engine] _ in engine }, guestServiceDirectory: home.path, clock: SystemClock(), desiredState: { _ in .init() },
                forcedStopGrace: .milliseconds(500)))
            self.home = home
        }

        func cleanup() async {
            await qemu.stop()
            try? FileManager.default.removeItem(atPath: home.path)
        }

        func call(_ method: String, _ params: JSONValue) async -> RPCResponse { await dispatcher.handle(RPCRequest(id: .int(1), method: method, params: params)) }
        func info() async throws -> Results.VMInfo { try #require(await call(Method.vmStatus, ["vm": "w"]).result).decode(Results.VMInfo.self) }
    }

    @Test func aDaemonStartsBesideAQEMUThatNeverAnswers() async throws {
        let f = try await Fixture(.neverGreets, attachTimeout: .milliseconds(500))
        #expect(await f.dispatcher.attachRunning().isEmpty)
        let info = try await f.info()
        #expect(info.state == "running" && info.pid == f.qemu.pid)
        #expect(info.agent?.problem?.contains("glov vm stop --force w") == true)
        #expect(VMDeletion.runs(info), "glov vm delete must not take it for stopped")
        await f.cleanup()
    }

    @Test func aVMGlovdIsNotConnectedToIsNotTakenForStopped() async throws {
        let f = try await Fixture(.neverGreets, attachTimeout: .milliseconds(500))
        for (method, params) in [
            (Method.vmConfigure, ["vm": "w", "cpus": 2]), (Method.snapshotCreate, ["vm": "w", "name": "s"]),
            (Method.snapshotList, ["vm": "w"]), (Method.vmStop, ["vm": "w"]),
        ] as [(String, JSONValue)] {
            let error = await f.call(method, params).error
            #expect(error?.message.contains("glovd is not connected to it") == true, "\(method): \(error?.message ?? "no error")")
        }
        #expect(await f.call(Method.vmStop, ["vm": "w", "force": true]).error == nil)
        await eventually("QEMU still runs") { !f.qemu.process.isRunning }  // Foundation learns of the exit a moment later
        #expect(try await f.info().state == "stopped")
        await f.cleanup()
    }

    @Test func aStopConnectsAgain() async throws {
        let f = try await Fixture(.answers)
        #expect(try await f.info().state == "running")
        let stopped = Task { try await f.runtime.powerOff(force: false) }
        await eventually("not connected") { await f.runtime.machine != nil }
        f.qemu.terminate()  // as the guest shuts down
        try await stopped.value
        #expect(await f.runtime.unattached() == nil)
        await f.cleanup()
    }

    @Test func aForcedStopDoesNotWaitForAnOperationThatHangs() async throws {
        let f = try await Fixture(.answersNothingAfter(command: "query-named-block-nodes"))
        #expect(try await f.runtime.reattach() != nil)
        let hung = Task { try await f.runtime.exclusive { _ = try await f.runtime.snapshots() } }
        await eventually("nothing holds the VM") { f.qemu.hangs }
        try await f.runtime.powerOff(force: true)
        await eventually("QEMU still runs") { !f.qemu.process.isRunning }  // Foundation learns of the exit a moment later
        _ = await hung.result
        await f.cleanup()
    }

    @Test func aForcedStopOfAStartThatHangsSucceeds() async throws {
        let f = try await Fixture(.neverGreets, attachTimeout: .seconds(100))
        let start = Task { try await f.runtime.exclusive { _ = try await f.runtime.start() } }
        await eventually("not starting") { await f.runtime.unattached() == nil }
        try await f.runtime.powerOff(force: true)
        await eventually("QEMU still runs") { !f.qemu.process.isRunning }  // Foundation learns of the exit a moment later
        _ = await start.result
        await f.cleanup()
    }
}
