import Foundation
import GlovCore
import Synchronization
import Testing

@testable import GlovDaemon
@testable import GlovDaemonAPI

@Suite struct DisplayTests {
    static let driver: [String: Data] = ["viogpudo.inf": Data("inf".utf8), "viogpudo.cat": Data("cat".utf8), "viogpudo.sys": Data("sys".utf8)]

    @Test(.timeLimit(.minutes(1)))
    func screenFitNeedsVirtioGPUAndAGuestServiceThatSetsTheSize() async throws {
        let f = try await GuestServiceFixture(running: true)
        defer { f.cleanup() }
        let fit = try JSONValue(encoding: Params.ScreenFit(vm: "win11", width: 1512, height: 950))

        let ramfb = await f.failure(Method.screenFit, fit)
        #expect(ramfb?.message.contains("glov vm configure win11 --display virtio-gpu") == true, "\(String(describing: ramfb))")
        #expect(!f.fake.requests.contains { $0.method == "display.set" })

        let virtio = try f.home.update("win11") { $0.display = .virtioGPU }
        let pending = await f.failure(Method.screenFit, fit)
        #expect(pending?.message.contains("shows ramfb") == true, "the running machine still shows ramfb until a restart")
        await f.dispatcher.attachMachineForTesting(FixtureMachine(config: virtio, processID: nil))
        let r = try await f.client.call(Method.screenFit, Params.ScreenFit(vm: "win11", width: 2560, height: 1440), as: Results.ScreenFit.self)
        #expect(r == .init(width: 1920, height: 1080))
        let sent = try #require(f.fake.requests.last { $0.method == "display.set" })
        #expect(sent.params["width"] == .int(2560) && sent.params["height"] == .int(1440))
        let status = try await f.client.call(Method.vmStatus, Params.VM(vm: "win11"), as: Results.VMInfo.self)
        #expect(status.display == "virtio-gpu")

        f.fake.supportsDisplay = false
        let old = await f.failure(Method.screenFit, fit)
        #expect(old?.message.contains("glov vm guest update win11") == true, "\(String(describing: old))")
    }

    @Test(.timeLimit(.minutes(1)))
    func aSwitchSavedForTheNextStartAsksForARestartNotTheSameSwitchAgain() async throws {
        let f = try await GuestServiceFixture(running: true)
        defer { f.cleanup() }
        // `vm display` saved virtio-gpu while the VM ran, as it must; the running machine keeps ramfb until a restart.
        let virtio = try f.home.update("win11") { $0.display = .virtioGPU }

        let pending = try await f.client.call(Method.vmStatus, Params.VM(vm: "win11"), as: Results.VMInfo.self)
        #expect(pending.display == "virtio-gpu", "the saved setting")
        #expect(pending.screenFits == false, "the viewer must not fit a screen the running machine cannot resize")
        let e = await f.failure(Method.screenFit, try JSONValue(encoding: Params.ScreenFit(vm: "win11", width: 1512, height: 950)))
        #expect(e?.message.contains("glov vm stop win11 && glov vm start win11") == true, "\(String(describing: e))")
        #expect(e?.message.contains("--display virtio-gpu") == false, "the switch is already saved: \(String(describing: e))")
        #expect(!f.fake.requests.contains { $0.method == "display.set" })

        await f.dispatcher.attachMachineForTesting(FixtureMachine(config: virtio, processID: nil))
        let started = try await f.client.call(Method.vmStatus, Params.VM(vm: "win11"), as: Results.VMInfo.self)
        #expect(started.screenFits == true, "started again with virtio-gpu")
    }

    @Test(.timeLimit(.minutes(1)))
    func switchingToVirtioGPUInstallsTheDriverFirstAndAppliesFromTheNextStart() async throws {
        let f = try await GuestServiceFixture(running: true)
        defer { f.cleanup() }
        await f.dispatcher.setDisplayDriverForTesting { Self.driver }
        let scripts = Mutex<[String]>([])
        let pnputilFails = Mutex(true)
        f.fake.script = { argv in
            guard argv.first == "powershell.exe", let cmd = argv.last, cmd.contains("pnputil") else { return [.exit(0)] }
            scripts.withLock { $0.append(cmd) }
            return pnputilFails.withLock { $0 } ? [.out("stdout", "viogpudo.inf is not in the driver store\n"), .exit(1)] : [.exit(0)]
        }
        let toVirtio = try JSONValue(encoding: Params.Display(vm: "win11", display: "virtio-gpu"))

        let failed = await f.failure(Method.vmDisplay, toVirtio)
        #expect(failed?.message.contains("cannot install the virtio-gpu driver") == true, "\(String(describing: failed))")
        #expect(failed?.message.contains("not in the driver store") == true)
        #expect(try f.home.loadConfig("win11").display == nil, "a guest without the driver keeps ramfb")

        pnputilFails.withLock { $0 = false }
        let r = try await f.client.call(Method.vmDisplay, Params.Display(vm: "win11", display: "virtio-gpu"), as: Results.Display.self)
        #expect(r == .init(vm: "win11", display: "virtio-gpu", restartRequired: true))
        #expect(try f.home.loadConfig("win11").display == .virtioGPU)
        let dir = VMDisplay.driverDirectory
        for (name, data) in Self.driver { #expect(f.fake.files[dir + "\\" + name] == data, "\(name)") }
        #expect(scripts.withLock { $0.last } == VMDisplay.driverScript(dir))

        // Back to ramfb needs no guest work; the running machine still has ramfb, so nothing waits for a restart.
        let count = scripts.withLock { $0.count }
        let back = try await f.client.call(Method.vmDisplay, Params.Display(vm: "win11", display: "ramfb"), as: Results.Display.self)
        #expect(back == .init(vm: "win11", display: "ramfb", restartRequired: false))
        #expect(scripts.withLock { $0.count } == count)

        let bad = await f.failure(Method.vmDisplay, try JSONValue(encoding: Params.Display(vm: "win11", display: "vga")))
        #expect(bad?.message.contains("ramfb or virtio-gpu") == true)
    }

    @Test(.timeLimit(.minutes(1)))
    func switchingAStoppedVMToVirtioGPUIsRefused() async throws {
        let f = try await GuestServiceFixture()
        defer { f.cleanup() }
        await f.dispatcher.setDisplayDriverForTesting { Self.driver }
        let e = await f.failure(Method.vmDisplay, try JSONValue(encoding: Params.Display(vm: "win11", display: "virtio-gpu")))
        #expect(e?.message.contains("glov vm wait win11 guest-ready") == true, "\(String(describing: e))")
        #expect(try f.home.loadConfig("win11").display == nil)
    }

    @Test(.timeLimit(.minutes(1)))
    func aMachineThatOffersSizesGetsTheWindowsSizeExactlyOnceTheDriverListsIt() async throws {
        let f = try await GuestServiceFixture(running: true)
        defer { f.cleanup() }
        let virtio = try f.home.update("win11") { $0.display = .virtioGPU }
        let machine = OfferingMachine(config: virtio, fake: f.fake)
        await f.dispatcher.attachMachineForTesting(machine)

        let r = try await f.client.call(Method.screenFit, Params.ScreenFit(vm: "win11", width: 2563, height: 1301), as: Results.ScreenFit.self)
        #expect(r == .init(width: 2560, height: 1301), "the width rounded down to a multiple of 8, past the fixed 1920x1080")
        #expect(await machine.offers == ["2560x1301"])
        #expect(f.fake.requests.filter { $0.method == "display.set" }.count > 1, "asked again until the driver listed it")

        await machine.refuse()
        let fixed = try await f.client.call(Method.screenFit, Params.ScreenFit(vm: "win11", width: 2000, height: 1200), as: Results.ScreenFit.self)
        #expect(fixed == .init(width: 1920, height: 1080), "without an offer, the largest fixed mode that fits")
    }
}

extension DisplayTests {
    @Test(.timeLimit(.minutes(1)))
    func aFitAsksAgainOnTheClockUntilTheDriverListsTheSizeOrTheWaitEnds() async throws {
        let f = try await GuestServiceFixture(running: true)
        defer { f.cleanup() }
        let virtio = try f.home.update("win11") { $0.display = .virtioGPU }
        let guest = try #require(await f.dispatcher.guestServiceForTesting("win11"))
        let clock = ManualClock()
        let display = VMDisplay(
            home: f.home, saved: virtio, running: OfferingMachine(config: virtio, fake: f.fake, lists: false),
            engine: QEMUEngine(home: f.home, secrets: SecretBroker(home: f.home, values: MemoryValues()), clock: clock), clock: clock, fitWait: .seconds(3), driverFiles: { [:] })
        func sets() -> Int { f.fake.requests.filter { $0.method == "display.set" }.count }

        let listed = Task { try await display.fit(width: 2560, height: 1301, guest: guest) }
        await clock.sleepers(atLeast: 1)
        #expect(sets() == 1, "the driver has not listed the offered size yet")
        f.fake.listedSizes.insert("2560x1301")
        clock.advance(by: .milliseconds(200))
        #expect(try await listed.value == .init(width: 2560, height: 1301))
        #expect(sets() == 2)

        let never = Task { try await display.fit(width: 2000, height: 1200, guest: guest) }
        for _ in 0..<15 {
            await clock.sleepers(atLeast: 1)
            clock.advance(by: .milliseconds(200))
        }
        #expect(try await never.value == .init(width: 1920, height: 1080), "the largest fixed mode, once the 3 s wait ends")
        #expect(sets() == 2 + 16)
    }
}

/// A QEMU machine whose guest's driver lists an offered size a little later, as viogpudo does (or, without `lists`,
/// only when the test puts it in `FakeGuestService.listedSizes`).
actor OfferingMachine: DisplaySizeOffering {
    nonisolated let config: VMConfig
    let fake: FakeGuestService
    var isRunning = true
    let processID: Int32? = nil
    private(set) var offers: [String] = []
    private var refusing = false
    private let lists: Bool
    init(config: VMConfig, fake: FakeGuestService, lists: Bool = true) { self.config = config; self.fake = fake; self.lists = lists }
    func guestIsRunning() async -> Bool { true }
    func stop(timeout: Duration) async { isRunning = false }
    func refuse() { refusing = true }
    func offerDisplaySize(width: Int, height: Int) async throws -> Bool {
        guard !refusing else { return false }
        offers.append("\(width)x\(height)")
        guard lists else { return true }
        Task { [fake] in
            try? await Task.sleep(for: .milliseconds(300))
            fake.listedSizes.insert("\(width)x\(height)")
        }
        return true
    }
}
