import Foundation
import Testing

@testable import GlovCore
@testable import GlovDaemon
@testable import GlovDaemonAPI

/// `vm create --storage`: the disk and snapshots outside the glov home, everything else in it.
@Suite struct VMStorageTests {
    /// A home, an "external drive" and a project folder beside each other.
    private struct Fixture {
        let root: String
        var home: GlovHome { GlovHome(path: root + "/home") }
        var drive: String { root + "/drive" }

        init() throws {
            root = try #require(HostPath.realpath(shortTempDir()))
            for d in ["/home", "/drive", "/project"] { try FileManager.default.createDirectory(atPath: root + d, withIntermediateDirectories: true) }
            FileManager.default.createFile(atPath: root + "/cloud.raw", contents: Data(count: 4096))
        }

        @discardableResult
        func add(_ name: String, storage: String? = nil) throws -> VMConfig {
            var p = LinuxProvisioner(name: name, image: root + "/cloud.raw", diskSize: 1 << 20)
            p.isolated = true
            p.storage = storage
            p.log = { _ in }
            return try p.create(in: home)
        }

        func unplug() throws { try FileManager.default.moveItem(atPath: drive, toPath: root + "/away") }
        func plug() throws { try FileManager.default.moveItem(atPath: root + "/away", toPath: drive) }
        func remove() { try? FileManager.default.removeItem(atPath: root) }

        func runtime(_ name: String) -> VMRuntime {
            VMRuntime(name: name, host: .init(
                home: home, engine: { _ in FixtureEngine() }, guestServiceDirectory: root, clock: SystemClock(), desiredState: { _ in .init() }))
        }
    }

    private func delete(_ name: String, in home: GlovHome) async throws -> VMDeletion.Outcome {
        try await VMDeletion.delete(name, in: home, isRunning: { _ in false }, confirm: { _ in true })
    }

    private func files(_ path: String) throws -> [String] { try FileManager.default.contentsOfDirectory(atPath: path).sorted() }

    @Test func onlyTheDiskIsOnTheDriveAndDeletingRemovesIt() async throws {
        let f = try Fixture()
        defer { f.remove() }
        let config = try f.add("ext", storage: f.drive)
        #expect(config.storage == f.drive + "/ext" && config.disk == f.drive + "/ext/disk.img")
        #expect(try files(f.drive + "/ext") == ["disk.img"])
        #expect(try FileManager.default.attributesOfItem(atPath: f.drive + "/ext")[.posixPermissions] as? Int == 0o700)
        #expect(try files(f.home.directory(of: "ext")).contains("secrets") && files(f.home.directory(of: "ext")).contains("vm.json"))
        #expect(try f.add("internal").storage == nil)
        #expect(try await delete("ext", in: f.home) == .deleted)
        #expect(try files(f.drive).isEmpty)
        #expect(f.home.vmNames() == ["internal"])
    }

    /// `storage` set by hand to a folder that holds more must not take that with it.
    @Test func deletingLeavesFilesThatAreNotTheVMs() async throws {
        let f = try Fixture()
        defer { f.remove() }
        try f.add("ext", storage: f.drive)
        FileManager.default.createFile(atPath: f.drive + "/ext/photo.jpg", contents: Data([1]))
        #expect(try await delete("ext", in: f.home) == .deleted)
        #expect(try files(f.drive + "/ext") == ["photo.jpg"])
    }

    @Test func snapshotsKeepClonesOnTheDriveAndTheEgressPolicyInTheHome() throws {
        let f = try Fixture()
        defer { f.remove() }
        let config = try f.add("ext", storage: f.drive)
        FileManager.default.createFile(atPath: config.firmwareVars, contents: Data("vars".utf8))
        let disk = try #require(config.disk)
        try Data("before".utf8).write(to: URL(fileURLWithPath: disk))
        try VZSnapshots.createStopped(config, name: "s")
        #expect(try files(f.drive + "/ext/snapshots/s") == ["disk.img"])
        #expect(try files(config.snapshotsDirectory + "/s") == ["efi-vars.fd", "egress.json", "harnesses.json", "snapshot.json"])
        try Data("after".utf8).write(to: URL(fileURLWithPath: disk))
        try VZSnapshots.revertStopped(config, name: "s")
        #expect(FileManager.default.contents(atPath: disk) == Data("before".utf8))
        try FileManager.default.removeItem(atPath: f.drive + "/ext/snapshots/s/disk.img")
        #expect(throws: SnapshotError.self) { try VZSnapshots.requireClones(config, VZSnapshots.find(config, "s")) }
        try VZSnapshots.delete(config, name: "s")
        #expect(try files(f.drive + "/ext/snapshots").isEmpty && files(config.snapshotsDirectory).isEmpty)
        // Clones a broken snapshot left do not block its name, and a discarded one leaves nothing.
        try FileManager.default.createDirectory(atPath: f.drive + "/ext/snapshots/s", withIntermediateDirectories: true)
        _ = try VZSnapshots.begin(config, name: "s")
        VZSnapshots.discard(config, name: "s")
        #expect(try files(f.drive + "/ext/snapshots").isEmpty && files(config.snapshotsDirectory).isEmpty)
        try VZSnapshots.createStopped(config, name: "s")
        #expect(try VZSnapshots.list(config).map(\.name) == ["s"])
        try VZSnapshots.commit(config, name: "live", staging: try VZSnapshots.begin(config, name: "live"), stateSize: 1, egress: nil)
        #expect(try files(config.snapshotsDirectory + "/live") == ["efi-vars.fd", "machine.json", "snapshot.json"])
    }

    @Test func aVMWhoseDriveIsAwayKeepsItsSettingsAndRefusesWhatNeedsTheDisk() async throws {
        let f = try Fixture()
        defer { f.remove() }
        try f.add("ext", storage: f.drive)
        try f.unplug()
        await #expect(throws: HomeError.storageUnavailable("ext", path: f.drive + "/ext")) { try await delete("ext", in: f.home) }
        #expect(throws: HomeError.exists("ext")) { try f.add("ext") }

        let d = Dispatcher(home: f.home)
        func call(_ method: String, _ params: some Encodable = Params.VM(vm: "ext")) async throws -> RPCResponse {
            await d.handle(RPCRequest(id: 1, method: method, params: try JSONValue(encoding: params)))
        }
        let status = try await call(Method.vmStatus).result?.decode(Results.VMInfo.self)
        #expect(status?.state == "storage unavailable" && status?.engine == "vz" && status?.egress != nil)
        #expect(status?.agent?.problem?.contains(f.drive + "/ext") == true)
        for method in [Method.vmStart, Method.snapshotList] {
            #expect(try await call(method).error?.message.contains(f.drive + "/ext") == true, "\(method)")
        }
        for method in [Method.snapshotCreate, Method.snapshotRevert, Method.snapshotDelete] {
            #expect(try await call(method, Params.Snapshot(vm: "ext", name: "s")).error?.message.contains(f.drive + "/ext") == true, "\(method)")
        }
        #expect(try await call(Method.vmConfigure, Params.Configure(vm: "ext", cpus: 1)).error?.message.contains(f.drive + "/ext") == true)
        #expect(!FileManager.default.fileExists(atPath: f.drive))

        // A link in its place, for example to a folder of the Mac, is not the storage.
        try FileManager.default.createSymbolicLink(atPath: f.drive, withDestinationPath: f.root + "/away")
        #expect(try GlovHome.missingStorage(f.home.loadConfig("ext")) == f.drive + "/ext")
        try FileManager.default.removeItem(atPath: f.drive)

        try f.plug()
        #expect(try await call(Method.vmStatus).result?.decode(Results.VMInfo.self).state == "stopped")
    }

    @Test func aRunningVMIsStoppedWhenItsDriveGoes() async throws {
        let f = try Fixture()
        defer { f.remove() }
        let ext = FixtureMachine(config: try f.add("ext", storage: f.drive)), other = FixtureMachine(config: try f.add("internal"))
        let d = Dispatcher(home: f.home)
        await d.attachMachineForTesting(ext)
        await d.attachMachineForTesting(other)
        await d.stopVMsWithoutStorage()
        #expect(await ext.isRunning)
        try f.unplug()
        await d.stopVMsWithoutStorage()
        #expect(await !ext.isRunning)
        #expect(await other.isRunning)
    }

    @Test func storageMustBeAnExistingAPFSFolderOutsideTheHomeAndEveryShare() throws {
        let f = try Fixture()
        defer { f.remove() }
        try f.add("a")
        try FileManager.default.createDirectory(atPath: f.root + "/project/vms", withIntermediateDirectories: true)
        try FileManager.default.createDirectory(atPath: f.drive + "/b", withIntermediateDirectories: true)
        try f.home.addShare(vm: "a", .init(name: "p", hostPath: f.root + "/project", guestPath: ""))
        try f.home.addShare(vm: "a", .init(name: "gone", hostPath: f.drive + "/b", guestPath: ""))
        for (storage, reason) in [
            (f.root + "/none", "not an existing directory"), ("/dev", "needs an APFS volume"), (f.home.path + "/a", "inside the glov home"),
            (f.root + "/project/vms", "overlaps share p of VM a"), (f.drive, "overlaps share gone of VM a"),
        ] {
            let error = #expect(throws: ProvisionError.self) { try f.add("b", storage: storage) }
            #expect(error?.description.contains(reason) == true, "\(storage): \(String(describing: error))")
        }
        // Deleting VM `outer` would take a disk in its snapshots directory.
        try f.add("outer", storage: f.drive)
        #expect(throws: ProvisionError.self) { try f.add("snapshots", storage: f.drive + "/outer") }
        _ = try FileManager.default.removeItem(atPath: f.home.directory(of: "outer"))
        // The share's folder may be gone, and be the very one a create would make.
        try FileManager.default.removeItem(atPath: f.drive + "/b")
        #expect(throws: ProvisionError.self) { try f.add("b", storage: f.drive) }
        try f.home.removeShare(vm: "a", "gone")
        // A folder of that name may be another home's VM, which a failed create must not remove.
        try FileManager.default.createDirectory(atPath: f.drive + "/b", withIntermediateDirectories: true)
        #expect(throws: ProvisionError.self) { try f.add("b", storage: f.drive) }
        #expect(FileManager.default.fileExists(atPath: f.drive + "/b"))
        #expect(f.home.vmNames() == ["a"] && !FileManager.default.fileExists(atPath: f.home.directory(of: "b")))
    }

    @Test func noShareReachesStorageEvenWhileTheDriveIsAway() throws {
        let f = try Fixture()
        defer { f.remove() }
        try f.add("a")
        try f.add("ext", storage: f.drive)
        try FileManager.default.createDirectory(atPath: f.drive + "/other", withIntermediateDirectories: true)
        for path in ["/ext", ""] {
            #expect(throws: VMConfig.ShareError.self) { try f.home.addShare(vm: "a", .init(name: "p", hostPath: f.drive + path, guestPath: "")) }
        }
        try f.home.addShare(vm: "a", .init(name: "p", hostPath: f.drive + "/other", guestPath: ""))
        try f.unplug()
        try FileManager.default.createDirectory(atPath: f.drive, withIntermediateDirectories: true)
        #expect(throws: VMConfig.ShareError.self) { try f.home.addShare(vm: "a", .init(name: "q", hostPath: f.drive, guestPath: "")) }
    }

    /// Every way to share asks `GlovHome.exposure`.
    @Test func noShareMayReachAProtectedFolder() throws {
        let f = try Fixture()
        defer { f.remove() }
        try f.add("a")
        try f.add("ext", storage: f.drive)
        let home = f.home.path, records = home + "/.sessions"
        for (path, name, isRefused) in [
            ("/", "p", true), (f.root, "p", true), (home, "p", true), (home + "/a/secrets", "p", true), (f.drive, "p", true),
            (f.drive + "/ext", "p", true), (f.drive + "/ext/snapshots", "p", true), (f.drive + "/ext2", "p", false), (f.root + "/project", "p", false),
            (home + "-old", "p", false), (records + "/a", "p", true), (records + "/a", HarnessSessions.shareName, false),
            (records, HarnessSessions.shareName, true), (records + "/a/b", HarnessSessions.shareName, true),
            (home + "/a", HarnessSessions.shareName, true),
        ] {
            #expect(try (f.home.exposure(of: path, asShare: name) != nil) == isRefused, "\(path) as \(name)")
        }
        // Nobody knows where the disk of a VM with an unreadable vm.json is.
        try Data("{".utf8).write(to: URL(fileURLWithPath: f.home.directory(of: "ext") + "/vm.json"))
        let error = #expect(throws: ProvisionError.self) { try f.home.exposure(of: f.root + "/project", asShare: "p") }
        #expect(error?.description.contains("VM ext") == true)
        #expect(throws: ProvisionError.self) { try f.home.requireKnownStorage() }
        // One without shares still starts; one with a share does not.
        try f.home.checkBeforeStart(f.home.loadConfig("a"))
        let shared = try f.home.update("a") { $0.shares = [.init(name: "p", hostPath: f.root + "/project", guestPath: "/mnt/p")] }
        #expect(throws: ProvisionError.self) { try f.home.checkBeforeStart(shared) }
    }

    /// A share added by hand to vm.json.
    @Test func aVMWhoseShareReachesTheHomeDoesNotStart() throws {
        let f = try Fixture()
        defer { f.remove() }
        var config = try f.add("a")
        config.shares = [.init(name: "p", hostPath: f.home.path, guestPath: "/mnt/p")]
        #expect(throws: VMConfig.ShareError.self) { try f.home.checkBeforeStart(config) }
        config.shares = [HarnessSessions.share(home: f.home.path, vm: "a")]
        try FileManager.default.createDirectory(atPath: config.shares[0].hostPath, withIntermediateDirectories: true)
        try f.home.checkBeforeStart(config)
    }

    /// As when a disk was moved by hand into a shared folder.
    @Test func aVMWhoseShareReachesStorageDoesNotStart() async throws {
        let f = try Fixture()
        defer { f.remove() }
        try f.add("a")
        try f.home.addShare(vm: "a", .init(name: "p", hostPath: f.root + "/project", guestPath: ""))
        try f.add("moved")
        try f.home.update("moved") { $0.storage = f.root + "/project" }
        let vm = f.runtime("a")
        await #expect(throws: VMConfig.ShareError.self) { _ = try await vm.start() }
        try f.home.removeShare(vm: "a", "p")
        _ = try await vm.start()
        await vm.stop(timeout: .zero)
    }

    @Test func aFailedCreateLeavesNothingOnTheDrive() throws {
        let f = try Fixture()
        defer { f.remove() }
        var p = LinuxProvisioner(name: "ext", image: f.root + "/cloud.raw", diskSize: 1 << 20)
        p.storage = f.drive
        p.log = { _ in }
        p.run = { _, _ in (1, "no") }
        #expect(throws: (any Error).self) { try p.create(in: f.home) }
        #expect(try files(f.drive).isEmpty && files(f.home.path).isEmpty)
    }

    /// Whoever can write to the drive must not get the guest another file of the Mac as its disk.
    @Test func aDiskOnTheDriveThatLeadsElsewhereIsRefused() throws {
        let f = try Fixture()
        defer { f.remove() }
        let disk = f.drive + "/d"
        func qcow2(version: UInt8 = 3, backing: UInt8 = 0, features: UInt8 = 0) -> Data {
            var h = [UInt8](repeating: 0, count: 104)
            h.replaceSubrange(0..<4, with: [0x51, 0x46, 0x49, 0xfb])
            (h[7], h[15], h[79]) = (version, backing, features)
            return Data(h)
        }
        for (data, ok) in [
            (qcow2(), true), (qcow2(features: 1), true), (qcow2(version: 2, features: 4), true),
            (qcow2(backing: 104), false), (qcow2(features: 4), false), (Data(count: 104), false), (Data(), false),
        ] {
            try data.write(to: URL(fileURLWithPath: disk))
            if ok { try GlovHome.requireOwnDisk(disk, engine: .qemu) } else {
                #expect(throws: ProvisionError.self) { try GlovHome.requireOwnDisk(disk, engine: .qemu) }
            }
        }
        try GlovHome.requireOwnDisk(disk, engine: .vz)
        try FileManager.default.createSymbolicLink(atPath: f.drive + "/link", withDestinationPath: f.root + "/cloud.raw")
        #expect(throws: ProvisionError.self) { try GlovHome.requireOwnDisk(f.drive + "/link", engine: .vz) }
    }

    @Test func aProjectInOrAroundStorageIsNotShared() throws {
        let f = try Fixture()
        defer { f.remove() }
        // Project shares must be below /Users or /Volumes.
        let drive = FileManager.default.homeDirectoryForCurrentUser.path + "/Library/Caches/glov-test-\(UUID().uuidString)"
        defer { try? FileManager.default.removeItem(atPath: drive) }
        try FileManager.default.createDirectory(atPath: drive + "/vms/project", withIntermediateDirectories: true)
        try f.add("ext", storage: drive + "/vms")
        for path in [drive, drive + "/vms/ext"] {
            let error = #expect(throws: ProvisionError.self) { try ProjectShare.samePath(path, name: "project", home: f.home) }
            #expect(error?.description.contains("which holds the disk of VM") == true)
        }
        #expect(try ProjectShare.samePath(drive + "/vms/project", name: "project", home: f.home).hostPath == drive + "/vms/project")
    }

    @Test func everythingThatOpensTheDiskRefusesStorageThatLeadsElsewhere() async throws {
        let f = try Fixture()
        defer { f.remove() }
        let config = try f.add("ext", storage: f.drive)
        FileManager.default.createFile(atPath: config.firmwareVars, contents: Data("vars".utf8))
        let d = Dispatcher(home: f.home)
        func error(_ method: String, _ params: some Encodable) async throws -> String {
            await d.handle(RPCRequest(id: 1, method: method, params: try JSONValue(encoding: params))).error?.message ?? ""
        }
        let snapshot = Params.Snapshot(vm: "ext", name: "s")
        #expect(try await error(Method.snapshotCreate, snapshot) == "")
        let clone = f.drive + "/ext/snapshots/s/disk.img", mine = f.root + "/project/mine"
        FileManager.default.createFile(atPath: mine, contents: Data("mine".utf8))

        try FileManager.default.removeItem(atPath: clone)
        try FileManager.default.createSymbolicLink(atPath: clone, withDestinationPath: mine)
        #expect(try await error(Method.snapshotRevert, snapshot).contains("neither a file nor a directory"))
        // A directory that cannot be listed may hide one.
        try FileManager.default.setAttributes([.posixPermissions: 0], ofItemAtPath: f.drive + "/ext/snapshots/s")
        #expect(throws: (any Error).self) { try GlovHome.requireStorage(config) }
        try FileManager.default.setAttributes([.posixPermissions: 0o700], ofItemAtPath: f.drive + "/ext/snapshots/s")
        try FileManager.default.removeItem(atPath: f.drive + "/ext/snapshots")
        try FileManager.default.createSymbolicLink(atPath: f.drive + "/ext/snapshots", withDestinationPath: f.root + "/project")
        #expect(try await error(Method.snapshotDelete, snapshot).contains("neither a file nor a directory"))
        try FileManager.default.removeItem(atPath: f.drive + "/ext/snapshots")

        let disk = try #require(config.disk)
        try FileManager.default.removeItem(atPath: disk)
        try FileManager.default.createSymbolicLink(atPath: disk, withDestinationPath: mine)
        #expect(try await error(Method.vmConfigure, Params.Configure(vm: "ext", diskSize: "1G")).contains("not a regular file"))
        #expect(try await error(Method.vmStart, Params.VM(vm: "ext")).contains("not a regular file"))
        #expect(try await delete("ext", in: f.home) == .deleted)
        #expect(FileManager.default.contents(atPath: mine) == Data("mine".utf8))
    }
}
