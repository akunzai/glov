import Foundation
import GlovCore
import GlovDaemonAPI

/// A QEMU VM's display (ramfb or virtio-gpu) and the screen fit virtio-gpu allows: switching the display, with
/// viogpudo put into the guest first, and fitting the guest's screen to the viewer's window. Holds no state: the
/// dispatcher makes one per call from the VM's running machine (nil when it is stopped) and keeps the machines, their
/// locks and Guest Services itself.
struct VMDisplay {
    let home: GlovHome
    /// The VM's vm.json as saved, whose display applies from the next start.
    let saved: VMConfig
    let running: (any Machine)?
    let engine: any VMEngine
    let clock: any GlovClock
    /// How long `fit` waits for the guest's driver to list an offered size.
    var fitWait: Duration
    /// viogpudo's files, by name, from the media cache.
    var driverFiles: @Sendable () throws -> [String: Data]

    /// Where `configure` puts viogpudo's files in the guest before `pnputil` takes them into the driver store.
    static let driverDirectory = #"C:\ProgramData\glov\drivers\viogpudo"#

    var name: String { saved.name }

    /// Whether `fit` can resize the guest's screen now: the VM runs, with virtio-gpu, past its Windows install.
    func screenFits() async -> Bool {
        await fitRefusal() == nil
    }

    /// Why `fit` cannot resize the guest's screen now, as the error to answer with; nil when it can.
    private func fitRefusal() async -> (any Error)? {
        if let refusal = engine.refusal(.display, vm: name) { return refusal }
        if let refusal = WindowsInstall.unfinished(saved) { return refusal }
        let shows = if let running, await running.isRunning { running.config.displayDevices } else { [VMConfig.Display]?.none }
        guard let shows else { return RPCError(code: RPCError.failed, message: "VM \(name) is not running") }
        if shows == [.virtioGPU] { return nil }
        // `configure` saves a switch to virtio-gpu while the VM runs; the machine keeps ramfb until it is started again.
        return saved.displayDevices == [.virtioGPU]
            ? RPCError(
                code: RPCError.failed,
                message: "VM \(name) shows ramfb until it is started again with virtio-gpu: glov vm stop \(name) && glov vm start \(name)")
            : RPCError(code: RPCError.failed, message: "VM \(name) shows ramfb, whose size is fixed: glov vm configure \(name) --display virtio-gpu")
    }

    /// `vm.display`: saves the VM's display for its next start. Before virtio-gpu, the guest gets its driver
    /// (viogpudo): a Windows guest without it shows nothing on virtio-gpu, so this needs the VM running and its Guest
    /// Service (`guest`) ready, and agent control (`requireControl`).
    func configure(_ raw: String, guest: VMGuestService?, requireControl: () throws -> Void) async throws -> Results.Display {
        guard let display = VMConfig.Display(rawValue: raw) else {
            throw ProvisionError("display must be \(VMConfig.Display.allCases.map(\.rawValue).joined(separator: " or ")), not \(raw)")
        }
        if let refusal = engine.refusal(.display, vm: name) { throw refusal }
        try WindowsInstall.requireFinished(saved)
        let isRunning = if let running { await running.isRunning } else { false }
        if display == .virtioGPU, saved.effectiveDisplay != .virtioGPU {
            try requireControl()
            guard isRunning, let guest, await guest.isReady else {
                throw ProvisionError(
                    "start VM \(name) and wait for its Guest Service (glov vm start \(name), then glov vm wait \(name) guest-ready): "
                        + "glov installs the virtio-gpu driver in the guest before switching")
            }
            let load = driverFiles
            let files = try await Blocking.run { try load() }
            try await installDriver(files, in: guest)
            DaemonLog.write("\(name): virtio-gpu driver installed in the guest")
        }
        let home = home, name = name
        _ = try await Blocking.run { try home.update(name) { $0.display = display } }
        let restartRequired = isRunning && running?.config.displayDevices != [display]
        return .init(vm: name, display: display.rawValue, restartRequired: restartRequired)
    }

    /// `screen.fit`: offers the guest the size asked for (as `PixelSize.screen(fitting:)` makes it), then has the Guest
    /// Service switch to it. The driver lists an offered size a moment later, so until then
    /// the guest answers with a fixed mode and is asked again. A machine that cannot offer sizes gets the largest fixed
    /// mode that fits.
    func fit(width: Int, height: Int, guest: VMGuestService) async throws -> Results.ScreenFit {
        if let refusal = await fitRefusal() { throw refusal }
        guard let size = PixelSize.screen(fitting: width, height) else {
            throw RPCError(code: RPCError.invalidParams, message: "width and height: each at least \(PixelSize.screenSides.lowerBound)")
        }
        let (width, height) = (size.width, size.height)
        var offered = false
        if let machine = running as? any DisplaySizeOffering {
            do { offered = try await machine.offerDisplaySize(width: width, height: height) } catch {
                DaemonLog.write("\(name): cannot offer the guest a \(width)x\(height) screen, so it gets a fixed size: \(error)")
            }
        }
        var fit = try await setSize(width: width, height: height, in: guest)
        let deadline = clock.now + fitWait
        while offered, fit != .init(width: width, height: height), clock.now < deadline {
            try await clock.sleep(for: .milliseconds(200))
            fit = try await setSize(width: width, height: height, in: guest)
        }
        return fit
    }

    // MARK: guest

    /// `display.set`: asks a Windows guest for a `width` x `height` screen; it switches to that mode when its driver has
    /// it, else to the largest that fits, and answers with the mode.
    private func setSize(width: Int, height: Int, in guest: VMGuestService) async throws -> Results.ScreenFit {
        let size = try await guest.client.displaySet(width: width, height: height)
        return .init(width: size.width, height: size.height)
    }

    /// Puts viogpudo (`files`, by name) into a Windows guest's driver store, so a virtio-gpu device gets its driver as
    /// soon as it appears. Throws unless the store then holds it.
    private func installDriver(_ files: [String: Data], in guest: VMGuestService) async throws {
        let dir = Self.driverDirectory
        for (file, data) in files.sorted(by: { $0.key < $1.key }) { try await guest.push(data: data, to: dir + "\\" + file) }
        let r = try await guest.execRun(
            .init(vm: name, argv: ["powershell.exe", "-NoProfile", "-Command", Self.driverScript(dir)], timeout: 120), maintenance: true)
        guard r.exited, r.code == 0 else {
            let output = r.tail.trimmingCharacters(in: .whitespacesAndNewlines)
            throw RPCError(
                code: RPCError.failed,
                message: "cannot install the virtio-gpu driver in VM \(name): pnputil "
                    + (r.exited ? "exited with \(r.code ?? -1)" : "did not finish") + (output.isEmpty ? "" : ": " + output))
        }
    }

    /// Sets viogpudo's `HWCursor`, which decides whether Windows leaves its pointer to the display device, and restarts the
    /// device to apply it (the screen goes black for a moment). Prints `changed` when it did; without a virtio-gpu
    /// device, or with the value already set, it does nothing. When the device does not restart, the old value goes
    /// back, so that the next try does not take the setting for applied.
    static func hostPointerScript(on: Bool) -> String {
        #"""
        $ErrorActionPreference = 'Stop'; $want = \#(on ? 1 : 0)
        $gpu = Get-PnpDevice -Class Display -PresentOnly -ErrorAction SilentlyContinue | Where-Object InstanceId -like 'PCI\VEN_1AF4&DEV_1050*' | Select-Object -First 1
        if (-not $gpu) { exit 0 }
        $driver = (Get-PnpDeviceProperty -InstanceId $gpu.InstanceId -KeyName DEVPKEY_Device_Driver).Data
        if (-not $driver) { exit 0 }
        $key = "HKLM:\SYSTEM\CurrentControlSet\Control\Class\$driver"
        $was = [int](Get-ItemProperty $key).HWCursor
        if ($was -eq $want) { exit 0 }
        Set-ItemProperty $key HWCursor $want -Type DWord
        pnputil /restart-device $gpu.InstanceId | Out-Host
        if ($LASTEXITCODE -ne 0) {
            Set-ItemProperty $key HWCursor $was -Type DWord
            Write-Output 'the display device did not restart: try again after glov vm reboot'; exit 1
        }
        Write-Output 'changed'; exit 0
        """#
    }

    /// Throws unless the VM can leave its pointer to the host (`VMConfig.hostPointer`) on the QEMU at `qemu`.
    func requireHostPointer(qemu: String?, sendsPointerImage: (String) -> Bool) throws {
        guard saved.displayDevices == [.virtioGPU] else {
            throw ProvisionError("the host pointer needs a virtio-gpu display: glov vm configure \(name) --display virtio-gpu")
        }
        guard let qemu, sendsPointerImage(qemu) else {
            throw ProvisionError(
                "the host pointer needs glov-qemu 11.1.3_2 or later, and \(qemu.map { "\($0) is not that" } ?? "no QEMU is installed"): brew install akunzai/tap/glov-qemu "
                    + "(or brew upgrade glov-qemu), then stop and start VM \(name)")
        }
    }

    /// `pnputil /add-driver` answers "already exists" and odd exit codes for a package it has, or one no device present
    /// uses yet, so success is the package being in the store afterwards.
    static func driverScript(_ dir: String) -> String {
        "pnputil /add-driver '\(dir)\\viogpudo.inf' /install | Out-Host; "
            + "if (pnputil /enum-drivers | Select-String -SimpleMatch 'viogpudo.inf') { exit 0 }; "
            + "Write-Output 'viogpudo.inf is not in the driver store'; exit 1"
    }
}
