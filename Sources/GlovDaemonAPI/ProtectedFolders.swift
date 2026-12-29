import Foundation
import GlovCore

/// The folders of the Mac that no share may reach: whoever controls a guest could read, and with an `rw` share change,
/// every VM's disk and secrets there.
extension GlovHome {
    /// Why sharing `path` (resolved) as share `name` would expose a protected folder; nil when it does not. Throws while a
    /// VM's vm.json cannot be read, as nobody knows then where that VM's disk is.
    func exposure(of path: String, asShare name: String) throws -> String? {
        let home = HostPath.realpath(self.path) ?? self.path
        if HostPath.overlap(home, path), !isRecordsFolder(path, share: name, home: home) {
            return "\(path) is, holds or lies inside the glov home \(home), which holds VM disks and secrets"
        }
        return try storageExposure(of: path)
    }

    /// `exposure` for the VMs' storage outside the home alone.
    func storageExposure(of path: String) throws -> String? {
        for (vm, storage) in try storages() where HostPath.overlap(storage, path) {
            return "\(path) is, holds or lies inside \(storage), which holds the disk of VM \(vm)"
        }
        return nil
    }

    /// Throws while a VM's vm.json cannot be read, when no share can be added (`exposure`): for a caller that adds one only
    /// after making something it would have to undo.
    public func requireKnownStorage() throws { _ = try storages() }

    /// The storage of each VM that has one outside the home.
    private func storages() throws -> [(vm: String, storage: String)] {
        try vmNames().compactMap { vm in
            do { return try loadConfig(vm).storage.map { (vm, $0) } } catch {
                // Deleted since it was listed.
                guard FileManager.default.fileExists(atPath: configPath(of: vm)) else { return nil }
                throw ProvisionError("cannot tell where the disk of VM \(vm) is: \(error)")
            }
        }
    }

    /// The conversation records share glov makes itself: a VM's own folder of `<home>/.sessions`.
    private func isRecordsFolder(_ path: String, share: String, home: String) -> Bool {
        let records = home + "/" + HarnessSessions.folder + "/"
        guard share == HarnessSessions.shareName, path.hasPrefix(records) else { return false }
        return GlovHome.isValid(name: String(path.dropFirst(records.count)))
    }
}
