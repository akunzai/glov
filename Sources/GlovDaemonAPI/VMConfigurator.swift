import Foundation
import GlovCore

/// Reconfigures a stopped VM's CPU count, memory size, virtual disk size (grow-only) and balloon device.
public struct VMConfigurator {
    public static let windowsResizePartitionScript =
        "$s=(Get-PartitionSupportedSize -DriveLetter C).SizeMax; if ((Get-Partition -DriveLetter C).Size -lt $s) { Resize-Partition -DriveLetter C -Size $s }"

    public static func pendingPartitionResizePath(_ directory: String) -> String {
        directory + "/resize-partition"
    }

    public static func pendingDNSResetPath(_ directory: String) -> String {
        directory + "/reset-dns"
    }

    public static func pendingSSHSetupPath(_ directory: String) -> String {
        directory + "/setup-ssh"
    }

    /// PowerShell snippet that sets (`servers` non-empty) or resets to DHCP (`servers` empty) the DNS servers on Windows
    /// QEMU VirtIO network adapters (falling back to any `Up` adapter), without relying on localized adapter aliases.
    public static func windowsDNSScript(_ servers: [String]) -> String {
        let args = servers.isEmpty
            ? "-ResetServerAddresses"
            : "-ServerAddresses @(" + servers.map { "'\($0)'" }.joined(separator: ",") + ")"
        return "$ErrorActionPreference = 'Stop'; "
            + "$a = @(Get-NetAdapter | Where-Object { $_.InterfaceDescription -like '*VirtIO*' }); "
            + "if (-not $a) { $a = @(Get-NetAdapter | Where-Object { $_.Status -eq 'Up' }) }; "
            + "if (-not $a) { throw 'no network adapter found' }; "
            + "foreach ($n in $a) { Set-DnsClientServerAddress -InterfaceIndex $n.ifIndex \(args) }"
    }

    var run: (String, [String]) throws -> (status: Int32, output: String) = LinuxProvisioner.runTool
    var findTool: (String) throws -> String = { $0 == "qemu-img" ? try VirtualMachine.findQEMUImg() : try VirtualMachine.find($0) }

    public init() {}

    /// Validates and applies `cpus`, `memory`, `diskSize`, `balloon` and port forward edits to `config` and its system disk on disk.
    public func configure(
        _ config: VMConfig, cpus: Int? = nil, memory: String? = nil, diskSize: String? = nil, balloon: Bool? = nil,
        addForwards: [VMConfig.PortForward] = [], removeForwardHostPorts: [Int] = [],
        requireChange: Bool = true
    ) throws -> VMConfig {
        if requireChange, cpus == nil, memory == nil, diskSize == nil, balloon == nil, addForwards.isEmpty, removeForwardHostPorts.isEmpty {
            throw ProvisionError("pass at least one of --cpus, --memory, --disk-size, --balloon, --forward or --remove-forward")
        }
        var updated = config
        if let balloon {
            guard config.engine == .qemu else {
                throw ProvisionError("--balloon is for QEMU (Windows) VMs; a VZ VM always has a balloon device")
            }
            updated.balloon = balloon
        }
        if !addForwards.isEmpty || !removeForwardHostPorts.isEmpty {
            guard config.engine == .qemu else {
                throw ProvisionError("--forward and --remove-forward are for QEMU (Windows) VMs; VZ VMs are reached directly")
            }
            var seenRemovals: Set<Int> = []
            var uniqueRemovals: [Int] = []
            for port in removeForwardHostPorts {
                guard (1...65535).contains(port) else { throw ProvisionError("port must be 1-65535: \(port)") }
                if seenRemovals.insert(port).inserted { uniqueRemovals.append(port) }
            }
            for port in uniqueRemovals {
                guard updated.portForwards.contains(where: { $0.host == port }) else {
                    if updated.sshPort == port {
                        throw ProvisionError("host port \(port) is VM \(config.name)'s SSH port, not a port forward")
                    }
                    throw ProvisionError("VM \(config.name) has no port forward for host port \(port)")
                }
                updated.portForwards.removeAll { $0.host == port }
            }
            for fwd in addForwards {
                guard (1...65535).contains(fwd.host), (1...65535).contains(fwd.guest) else {
                    throw ProvisionError("port forward must be HOST:GUEST with ports 1-65535: \(fwd.host):\(fwd.guest)")
                }
                if updated.sshPort == fwd.host {
                    throw ProvisionError("host port \(fwd.host) is already used by SSH on VM \(config.name)")
                }
                if let existing = updated.portForwards.first(where: { $0.host == fwd.host }) {
                    if existing.guest == fwd.guest { continue }
                    throw ProvisionError(
                        "host port \(fwd.host) is already forwarded to guest port \(existing.guest) on VM \(config.name); remove it first with --remove-forward \(fwd.host)"
                    )
                }
                updated.portForwards.append(fwd)
            }
        }
        if let cpus {
            guard cpus >= 1 else { throw ProvisionError("--cpus must be at least 1") }
            updated.cpus = cpus
        }
        if let memory {
            let trimmed = memory.trimmingCharacters(in: .whitespaces)
            guard VMConfig.bytes(trimmed) != nil else { throw ProvisionError("cannot read --memory \(memory)") }
            updated.memory = trimmed
        }
        if let diskSize {
            guard let targetBytes = VMConfig.bytes(diskSize) else { throw ProvisionError("cannot read --disk-size \(diskSize)") }
            try growDisk(of: updated, to: targetBytes)
        }
        return updated
    }

    private func growDisk(of config: VMConfig, to targetBytes: UInt64) throws {
        guard let disk = config.disk, FileManager.default.fileExists(atPath: disk) else {
            throw ProvisionError("VM \(config.name) has no system disk to resize")
        }
        switch config.engine {
        case .vz:
            let current = (try FileManager.default.attributesOfItem(atPath: disk)[.size] as? UInt64) ?? 0
            if targetBytes < current {
                throw ProvisionError("cannot shrink disk of VM \(config.name) from \(current) to \(targetBytes) bytes; --disk-size only grows")
            }
            if targetBytes > current {
                let handle = try FileHandle(forWritingTo: URL(fileURLWithPath: disk))
                try handle.truncate(atOffset: targetBytes)
                try handle.close()
            }
        case .qemu:
            let qemuImg: String
            do { qemuImg = try findTool("qemu-img") } catch {
                throw ProvisionError("\(error) (brew install qemu): needed to inspect and resize the qcow2 disk")
            }
            let info = try run(qemuImg, ["info", "--output=json", disk])
            guard info.status == 0 else {
                throw ProvisionError("qemu-img info failed: \(info.output.trimmingCharacters(in: .whitespacesAndNewlines))")
            }
            let parsed = try JSONDecoder().decode(JSONValue.self, from: Data(info.output.utf8))
            let current: UInt64
            if case .int(let v)? = parsed["virtual-size"], v >= 0 {
                current = UInt64(v)
            } else if case .double(let v)? = parsed["virtual-size"], v >= 0 {
                current = UInt64(v)
            } else {
                throw ProvisionError("qemu-img info did not report virtual-size for \(disk)")
            }
            if targetBytes < current {
                throw ProvisionError("cannot shrink disk of VM \(config.name) from \(current) to \(targetBytes) bytes; --disk-size only grows")
            }
            if targetBytes > current {
                let snapshots = Snapshots.parse(parsed["snapshots"])
                if !snapshots.isEmpty {
                    throw ProvisionError(
                        "cannot resize qcow2 disk of VM \(config.name) while snapshots exist (\(snapshots.map(\.name).joined(separator: ", "))); delete snapshots first"
                    )
                }
                let resized = try run(qemuImg, ["resize", disk, String(targetBytes)])
                guard resized.status == 0 else {
                    throw ProvisionError("qemu-img resize failed: \(resized.output.trimmingCharacters(in: .whitespacesAndNewlines))")
                }
                FileManager.default.createFile(
                    atPath: Self.pendingPartitionResizePath(config.directory), contents: Data(), attributes: [.posixPermissions: 0o600])
            }
        }
    }
}
