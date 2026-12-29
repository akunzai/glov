import Foundation
import GlovCore

/// `vm create --storage DIR`: the disk and snapshots are in `DIR/<name>`, for example on an external drive, and vm.json,
/// secrets and logs stay in the glov home. What is on the drive is the guest's data, never glov's settings, so whoever can
/// write to the drive cannot widen what the VM may reach on the Mac.
extension GlovHome {
    /// The storage of a VM, when it is not there: its drive is not connected, or a link stands in its place.
    public static func missingStorage(_ config: VMConfig) -> String? {
        guard let storage = config.storage, HostPath.realpath(storage) != storage else { return nil }
        return storage
    }

    static func requireStorageThere(_ config: VMConfig) throws {
        if let missing = missingStorage(config) { throw HomeError.storageUnavailable(config.name, path: missing) }
    }

    /// For everything that opens the disk or a snapshot: the storage is there, and nothing in it leads elsewhere.
    public static func requireStorage(_ config: VMConfig) throws {
        try requireStorageThere(config)
        guard let storage = config.storage else { return }
        if let disk = config.disk { try requireOwnDisk(disk, engine: config.engine) }
        let snapshots = storage + "/snapshots"
        if type(of: snapshots) != nil { try requireNoLinks(snapshots) }
    }

    /// Refuses a tree that holds anything but files and directories, or that cannot be read.
    private static func requireNoLinks(_ path: String) throws {
        switch type(of: path) {
        case S_IFREG: return
        case S_IFDIR: for entry in try FileManager.default.contentsOfDirectory(atPath: path) { try requireNoLinks(path + "/" + entry) }
        default: throw ProvisionError("\(path) is neither a file nor a directory; glov does not use the storage it is in")
        }
    }

    /// The file type at `path`, not following a link; nil when nothing is there.
    private static func type(of path: String) -> mode_t? {
        var s = stat()
        return lstat(path, &s) == 0 ? s.st_mode & S_IFMT : nil
    }

    /// Every VM's storage, resolved: no share may overlap one.
    private var storageDirectories: [String] { vmNames().compactMap { try? loadConfig($0).storage } }


    /// The VM storage that sharing `path` (resolved) would expose.
    func storageOverlapping(_ path: String) -> String? { storageDirectories.first { HostPath.overlap($0, path) } }

    /// What a VM needs before it starts: its storage, and no share that reaches any VM's storage
    /// (`checkShare` and `checkStorage` see to that, but not for a disk moved by hand).
    public func checkBeforeStart(_ config: VMConfig) throws {
        try Self.requireStorage(config)
        for share in config.shares {
            let shared = HostPath.realpath(share.hostPath) ?? share.hostPath
            guard let storage = storageOverlapping(shared) else { continue }
            throw VMConfig.ShareError.invalid("share \(share.name) (\(shared)) reaches \(storage), which holds a VM's disk: glov share remove \(config.name) \(share.name)")
        }
    }

    /// A disk on a drive others can write to must not lead the guest to another file of the Mac: neither a link, nor a
    /// qcow2 image that names a backing file or an external data file, which QEMU would open.
    /// https://www.qemu.org/docs/master/interop/qcow2.html
    static func requireOwnDisk(_ disk: String, engine: VMConfig.Engine) throws {
        guard let type = type(of: disk) else { throw ProvisionError("disk \(disk): \(String(cString: strerror(errno)))") }
        guard type == S_IFREG else { throw ProvisionError("disk \(disk) is not a regular file; glov does not start a VM from it") }
        guard engine == .qemu else { return }
        let h = try FileHandle(forReadingFrom: URL(fileURLWithPath: disk))
        defer { try? h.close() }
        let header = [UInt8](try h.read(upToCount: 80) ?? Data())
        guard header.count == 80, Array(header[0..<4]) == [0x51, 0x46, 0x49, 0xfb] else { throw ProvisionError("disk \(disk) is not a qcow2 image") }
        let hasBackingFile = header[8..<16].contains { $0 != 0 }
        // Version 3 has the incompatible features at byte 72, big-endian; bit 2 is the external data file.
        let hasDataFile = header[7] >= 3 && header[79] & 4 != 0
        guard !hasBackingFile, !hasDataFile else { throw ProvisionError("disk \(disk) refers to another file; glov does not start a VM from it") }
    }

    /// `storage` resolved, or why VM `name` cannot be put there. It must exist: creating it would write to the internal
    /// drive when the external one is not mounted.
    @discardableResult
    public func checkStorage(_ storage: String, for name: String) throws -> String {
        let given = VMConfig.Share.absolute(storage, directory: FileManager.default.currentDirectoryPath)
        var isDirectory = ObjCBool(false)
        guard FileManager.default.fileExists(atPath: given, isDirectory: &isDirectory), isDirectory.boolValue, let real = HostPath.realpath(given) else {
            throw ProvisionError("--storage \(given) is not an existing directory: connect its drive, or create the folder first")
        }
        let home = HostPath.realpath(path) ?? path
        guard real != home, !real.hasPrefix(home + "/") else { throw ProvisionError("--storage \(real) lies inside the glov home \(home)") }
        var fs = statfs()
        guard statfs(real, &fs) == 0 else { throw ProvisionError("cannot inspect \(real): \(String(cString: strerror(errno)))") }
        let type = withUnsafeBytes(of: fs.f_fstypename) { String(decoding: $0.prefix { $0 != 0 }, as: UTF8.self) }
        guard type == "apfs" else { throw ProvisionError("--storage \(real) is on \(type); a VM needs an APFS volume") }
        if let other = storageOverlapping(real + "/" + name) { throw ProvisionError("\(real)/\(name) overlaps \(other), which holds another VM's disk; choose another folder") }
        for vm in vmNames() {
            // The share's folder may be gone, and be the very one made here.
            if let share = try loadConfig(vm).shares.first(where: { HostPath.overlap(real + "/" + name, HostPath.realpath($0.hostPath) ?? $0.hostPath) }) {
                throw ProvisionError("\(real)/\(name) overlaps share \(share.name) of VM \(vm), whose guest could read the new VM's disk; choose another folder")
            }
        }
        return real
    }

    /// Creates `<storage>/<name>` (0700) for a new VM. Like `makeVMDirectory`, only the call that returns it made it.
    func makeStorage(_ name: String, in storage: String) throws -> String {
        let dir = try checkStorage(storage, for: name) + "/" + name
        guard mkdir(dir, 0o700) == 0 else { throw ProvisionError("cannot create \(dir): \(String(cString: strerror(errno)))") }
        return dir
    }

    /// Deletes a VM's disk and snapshots from its storage, then the directory if nothing else is in it: `storage` may have
    /// been set by hand to a folder that holds more.
    static func removeStorage(_ config: VMConfig) throws {
        try requireStorageThere(config)  // the drive may have gone while the user was asked
        guard let storage = config.storage else { return }
        let fm = FileManager.default
        let disk = config.disk.flatMap { $0.hasPrefix(storage + "/") ? $0 : nil }
        for file in [disk, disk.map { $0 + ".revert" }, storage + "/snapshots", storage + "/.DS_Store"].compactMap({ $0 })
        where (try? fm.attributesOfItem(atPath: file)) != nil {
            try fm.removeItem(atPath: file)
        }
        rmdir(storage)
    }

    /// Whether macOS ignores file ownership at `path`, as it does on an external drive by default.
    public static func ignoresOwnership(_ path: String) -> Bool {
        var fs = statfs()
        return statfs(path, &fs) == 0 && fs.f_flags & UInt32(MNT_IGNORE_OWNERSHIP) != 0
    }
}
