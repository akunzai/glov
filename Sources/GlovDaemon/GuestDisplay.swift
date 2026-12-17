import Foundation
import GlovCore
import GlovDaemonAPI

extension VMGuestService {
    /// Where `installDisplayDriver` puts viogpudo's files in the guest before `pnputil` takes them into the driver store.
    static let displayDriverDirectory = #"C:\ProgramData\glov\drivers\viogpudo"#

    /// `display.set`: asks a Windows guest for a `width` x `height` screen; it switches to that mode when its driver has
    /// it, else to the largest that fits, and answers with the mode.
    func fitDisplay(width: Int, height: Int) async throws -> Results.ScreenFit {
        let r: JSONValue
        do {
            r = try await channel.request("display.set", ["width": .int(width), "height": .int(height)])
        } catch GuestServiceError.remote(let code, _) where code == RPCError.methodNotFound {
            throw RPCError(
                code: RPCError.failed,
                message: "VM \(config.name)'s Guest Service cannot set the screen size: update it with glov vm guest update \(config.name)")
        }
        guard case .int(let w)? = r["width"], case .int(let h)? = r["height"] else {
            throw GuestServiceError.protocolViolation("display.set answered without a width and height")
        }
        return .init(width: w, height: h)
    }

    /// Puts viogpudo (`files`, by name, from `WindowsMedia.displayDriver`) into a Windows guest's driver store, so a
    /// virtio-gpu device gets its driver as soon as it appears. Throws unless the store then holds it.
    func installDisplayDriver(_ files: [String: Data]) async throws {
        let dir = Self.displayDriverDirectory
        for (name, data) in files.sorted(by: { $0.key < $1.key }) { try await push(data: data, to: dir + "\\" + name) }
        let r = try await execRun(.init(vm: config.name, argv: ["powershell.exe", "-NoProfile", "-Command", Self.displayDriverScript(dir)], timeout: 120), maintenance: true)
        guard r.exited, r.code == 0 else {
            let output = r.tail.trimmingCharacters(in: .whitespacesAndNewlines)
            throw RPCError(
                code: RPCError.failed,
                message: "cannot install the virtio-gpu driver in VM \(config.name): pnputil "
                    + (r.exited ? "exited with \(r.code ?? -1)" : "did not finish") + (output.isEmpty ? "" : ": " + output))
        }
    }

    /// `pnputil /add-driver` answers "already exists" and odd exit codes for a package it has, or one no device present
    /// uses yet, so success is the package being in the store afterwards.
    static func displayDriverScript(_ dir: String) -> String {
        "pnputil /add-driver '\(dir)\\viogpudo.inf' /install | Out-Host; "
            + "if (pnputil /enum-drivers | Select-String -SimpleMatch 'viogpudo.inf') { exit 0 }; "
            + "Write-Output 'viogpudo.inf is not in the driver store'; exit 1"
    }
}
