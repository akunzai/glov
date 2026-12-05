import Foundation

/// Host-side pending-work marker files stored inside a VM's directory until the next Guest Service session completes them.
enum PendingGuestWork: String, Sendable, Equatable, CaseIterable {
    case partitionResize = "resize-partition"
    case dnsReset = "reset-dns"
    case sshSetup = "setup-ssh"

    static let windowsResizePartitionScript =
        "$s=(Get-PartitionSupportedSize -DriveLetter C).SizeMax; if ((Get-Partition -DriveLetter C).Size -lt $s) { Resize-Partition -DriveLetter C -Size $s }"

    func path(in directory: String) -> String {
        directory + "/" + rawValue
    }

    static func isPending(_ work: Self, in directory: String) -> Bool {
        FileManager.default.fileExists(atPath: work.path(in: directory))
    }

    static func mark(_ work: Self, in directory: String) {
        FileManager.default.createFile(atPath: work.path(in: directory), contents: Data(), attributes: [.posixPermissions: 0o600])
    }

    static func clear(_ work: Self, in directory: String) {
        try? FileManager.default.removeItem(atPath: work.path(in: directory))
    }
}
