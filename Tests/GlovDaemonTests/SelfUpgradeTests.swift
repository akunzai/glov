import CryptoKit
import Foundation
import GlovCore
import GlovDaemonAPI
import Synchronization
import Testing

@Suite struct SelfUpgradeTests {
    private final class FakeFetcher: SelfUpgrade.ReleaseFetcher {
        let calls = Mutex<Int>(0)
        let releaseResult: Result<SelfUpgrade.ReleaseInfo, any Error>

        init(_ result: Result<SelfUpgrade.ReleaseInfo, any Error>) {
            self.releaseResult = result
        }

        func fetchRelease(tag: String?, timeout: TimeInterval) async throws -> SelfUpgrade.ReleaseInfo {
            calls.withLock { $0 += 1 }
            return try releaseResult.get()
        }

        func download(url: URL, timeout: TimeInterval) async throws -> Data {
            Data()
        }
    }

    @Test func semverParsingPrecedenceAndDevBuildDetection() {
        #expect(SelfUpgrade.Semver.parse("v0.4.0") == .init(major: 0, minor: 4, patch: 0, prerelease: []))
        #expect(SelfUpgrade.Semver.parse("0.4.0+v0.4.0") == .init(major: 0, minor: 4, patch: 0, prerelease: []))
        #expect(SelfUpgrade.Semver.parse("v0.4.0-rc.2+meta") == .init(major: 0, minor: 4, patch: 0, prerelease: ["rc", "2"]))
        #expect(SelfUpgrade.Semver.parse("dev") == nil)
        #expect(SelfUpgrade.Semver.parse("0.4") == nil)

        #expect(SelfUpgrade.Semver.isNewer("v0.4.0", than: "0.3.0"))
        #expect(!SelfUpgrade.Semver.isNewer("0.3.0", than: "0.3.0+v0.3.0"))
        #expect(!SelfUpgrade.Semver.isNewer("0.2.9", than: "0.3.0"))
        #expect(SelfUpgrade.Semver.isNewer("0.4.0", than: "0.4.0-rc.1"))
        #expect(SelfUpgrade.Semver.isNewer("0.4.0-rc.10", than: "0.4.0-rc.2"))
        #expect(!SelfUpgrade.Semver.isNewer("0.4.0", than: "dev"))

        #expect(!SelfUpgrade.isDevBuild(version: "0.4.0"))
        #expect(!SelfUpgrade.isDevBuild(version: "0.4.0+v0.4.0"))
        #expect(SelfUpgrade.isDevBuild(version: "dev"))
        #expect(SelfUpgrade.isDevBuild(version: "0.3.0+v0.3.0-15-g14ad8a6"))
        #expect(SelfUpgrade.isDevBuild(version: "0.3.0+v0.3.0-dirty"))
    }

    @Test func installLayoutClassificationProtectsSourceAndHomebrew() {
        #expect(
            SelfUpgrade.classifyInstall(executablePath: "/repo/.build/release/glov", version: "0.4.0+v0.4.0")
                == .sourceBuild(path: "/repo/.build/release/glov"))
        #expect(
            SelfUpgrade.classifyInstall(executablePath: "/Users/me/.local/opt/glov/glov", version: "dev")
                == .sourceBuild(path: "/Users/me/.local/opt/glov/glov"))
        #expect(
            SelfUpgrade.classifyInstall(executablePath: "/Users/me/.local/opt/glov/glov", version: "0.3.0+v0.3.0-4-gabc1234")
                == .sourceBuild(path: "/Users/me/.local/opt/glov/glov"))
        #expect(
            SelfUpgrade.classifyInstall(executablePath: "/opt/homebrew/Cellar/glov/0.4.0/bin/glov", version: "0.4.0+v0.4.0")
                == .homebrew(path: "/opt/homebrew/Cellar/glov/0.4.0/bin/glov"))
        #expect(
            SelfUpgrade.classifyInstall(executablePath: "/Users/me/.local/opt/glov/glov", version: "0.3.0+v0.3.0")
                == .releaseBundle(directory: "/Users/me/.local/opt/glov"))
    }

    @Test func checkResultMatchesExactMacOSArchiveAndComputesAvailability() {
        let release = SelfUpgrade.ReleaseInfo(
            tagName: "v0.4.0",
            htmlURL: "https://github.com/akunzai/glov/releases/tag/v0.4.0",
            assets: [
                .init(name: "glov-0.4.0-windows-x64.zip", browserDownloadURL: "https://example.test/win.zip", size: 100),
                .init(name: "glov-0.4.0-macos-arm64.tar.gz", browserDownloadURL: "https://example.test/mac.tar.gz", size: 200),
                .init(name: "glov-0.4.0-macos-arm64.tar.gz.sha256", browserDownloadURL: "https://example.test/mac.tar.gz.sha256", size: 80),
            ])
        let newer = SelfUpgrade.buildCheckResult(currentVersion: "0.3.0+v0.3.0", release: release, pinned: false)
        #expect(newer.updateAvailable)
        #expect(newer.latestVersion == "0.4.0")
        #expect(newer.assetName == "glov-0.4.0-macos-arm64.tar.gz")
        #expect(newer.assetURL == "https://example.test/mac.tar.gz")
        #expect(newer.checksumURL == "https://example.test/mac.tar.gz.sha256")

        let same = SelfUpgrade.buildCheckResult(currentVersion: "0.4.0+v0.4.0", release: release, pinned: false)
        #expect(!same.updateAvailable)

        let downgrade = SelfUpgrade.buildCheckResult(currentVersion: "0.5.0+v0.5.0", release: release, pinned: true)
        #expect(downgrade.updateAvailable)
    }

    @Test func sha256VerificationRejectsMismatchAndMissingEntries() throws {
        let data = Data("release bytes".utf8)
        let digest = SHA256.hash(data: data).map { String(format: "%02x", $0) }.joined()
        let name = "glov-0.4.0-macos-arm64.tar.gz"
        try SelfUpgrade.verifySHA256(archiveData: data, archiveName: name, sha256Text: "\(digest)  \(name)\n")
        try SelfUpgrade.verifySHA256(archiveData: data, archiveName: name, sha256Text: "\(digest.uppercased()) *\(name)\n")

        #expect(throws: SelfUpgradeError.self) {
            try SelfUpgrade.verifySHA256(archiveData: data, archiveName: name, sha256Text: String(repeating: "0", count: 64) + "  \(name)\n")
        }
        #expect(throws: SelfUpgradeError.self) {
            try SelfUpgrade.verifySHA256(archiveData: data, archiveName: name, sha256Text: "\(digest)  other.tar.gz\n")
        }
    }

    @Test(.timeLimit(.minutes(1)))
    func stageAndSwapBundleReplacesAtomicallyAndRejectsInvalidArchives() async throws {
        let root = try shortTempDir()
        defer { try? FileManager.default.removeItem(atPath: root) }
        let fm = FileManager.default

        // Set up an installed bundle and a symlink pointing at it (as ~/.local/bin/glov does).
        let installDir = root + "/opt-glov"
        let linkDir = root + "/bin"
        try fm.createDirectory(atPath: installDir, withIntermediateDirectories: true)
        try fm.createDirectory(atPath: linkDir, withIntermediateDirectories: true)
        try Data("#!/bin/sh\necho old\n".utf8).write(to: URL(fileURLWithPath: installDir + "/glov"))
        try fm.setAttributes([.posixPermissions: 0o755], ofItemAtPath: installDir + "/glov")
        let symlink = linkDir + "/glov"
        try fm.createSymbolicLink(atPath: symlink, withDestinationPath: installDir + "/glov")

        // Build a valid new bundle tarball.
        let buildRoot = root + "/build"
        let folderName = "glov-0.4.0-macos-arm64"
        let bundleSrc = buildRoot + "/" + folderName
        try fm.createDirectory(atPath: bundleSrc + "/guest-services/linux-arm64", withIntermediateDirectories: true)
        try fm.createDirectory(atPath: bundleSrc + "/guest-services/windows-arm64", withIntermediateDirectories: true)
        for exe in ["glov", "glovd", "glov-image"] {
            let p = bundleSrc + "/" + exe
            try Data("#!/bin/sh\necho new-\(exe)\n".utf8).write(to: URL(fileURLWithPath: p))
            try fm.setAttributes([.posixPermissions: 0o755], ofItemAtPath: p)
        }
        try Data("{\"version\":\"0.4.0\"}".utf8).write(to: URL(fileURLWithPath: bundleSrc + "/guest-services/linux-arm64/manifest.json"))
        try Data("{\"version\":\"0.4.0\"}".utf8).write(to: URL(fileURLWithPath: bundleSrc + "/guest-services/windows-arm64/manifest.json"))

        let archiveName = "glov-0.4.0-macos-arm64.tar.gz"
        let archivePath = root + "/" + archiveName
        let tar = Process()
        tar.executableURL = URL(fileURLWithPath: "/usr/bin/tar")
        tar.arguments = ["-C", buildRoot, "-czf", archivePath, folderName]
        try await runToExit(tar)
        #expect(tar.terminationStatus == 0)

        let archiveData = try Data(contentsOf: URL(fileURLWithPath: archivePath))
        let digest = SHA256.hash(data: archiveData).map { String(format: "%02x", $0) }.joined()
        let shaText = "\(digest)  \(archiveName)\n"

        // Bad checksum keeps the original install untouched.
        #expect(throws: SelfUpgradeError.self) {
            try SelfUpgrade.stageAndSwapBundle(
                archiveData: archiveData, archiveName: archiveName, sha256Text: String(repeating: "a", count: 64) + "  \(archiveName)\n",
                installDir: installDir)
        }
        #expect(try String(contentsOfFile: symlink, encoding: .utf8).contains("old"))

        // Incomplete tarball fails validation before touching the existing install.
        let badSrc = root + "/bad-src/" + folderName
        try fm.createDirectory(atPath: badSrc, withIntermediateDirectories: true)
        try Data("x".utf8).write(to: URL(fileURLWithPath: badSrc + "/glov"))
        let badArchivePath = root + "/bad.tar.gz"
        let badTar = Process()
        badTar.executableURL = URL(fileURLWithPath: "/usr/bin/tar")
        badTar.arguments = ["-C", root + "/bad-src", "-czf", badArchivePath, folderName]
        try await runToExit(badTar)
        let badData = try Data(contentsOf: URL(fileURLWithPath: badArchivePath))
        let badDigest = SHA256.hash(data: badData).map { String(format: "%02x", $0) }.joined()
        #expect(throws: SelfUpgradeError.self) {
            try SelfUpgrade.stageAndSwapBundle(
                archiveData: badData, archiveName: archiveName, sha256Text: "\(badDigest)  \(archiveName)\n", installDir: installDir)
        }
        #expect(try String(contentsOfFile: symlink, encoding: .utf8).contains("old"))

        // Valid swap replaces installDir atomically while keeping backupDir until caller deletes it.
        let backupDir = try SelfUpgrade.stageAndSwapBundle(
            archiveData: archiveData, archiveName: archiveName, sha256Text: shaText, installDir: installDir)
        #expect(fm.fileExists(atPath: backupDir + "/glov"))
        #expect(try String(contentsOfFile: backupDir + "/glov", encoding: .utf8).contains("old"))
        #expect(try String(contentsOfFile: symlink, encoding: .utf8).contains("new-glov"))
        #expect(fm.isExecutableFile(atPath: installDir + "/glovd"))
        #expect(fm.isExecutableFile(atPath: installDir + "/glov-image"))
        #expect(fm.fileExists(atPath: installDir + "/guest-services/linux-arm64/manifest.json"))
    }

    @Test func dailyNoticeFilteringAndThrottling() async throws {
        let releaseExe = "/Users/me/.local/opt/glov/glov"
        let releaseVersion = "0.3.0+v0.3.0"
        let cleanEnv: [String: String] = ["TERM": "xterm-256color"]

        // Allowed interactive management commands:
        for args in [["vm", "list"], ["host", "install"], ["version"], ["egress", "list", "vm1"], ["secret", "list"],
                     ["agent", "claude"], ["agent", "codex", "--new"]] {
            #expect(UpdateCheck.shouldRunNotice(
                arguments: args, environment: cleanEnv, isStderrTTY: true, version: releaseVersion, executablePath: releaseExe), "\(args)")
        }

        // Excluded commands, flags, environments, and dev builds:
        for args in [["mcp"], ["exec", "win11", "--", "true"], ["ssh", "win11"], ["ssh-relay", "win11"], ["cp", "a", "b"],
                     ["guide"], ["agent", "claude", "--help"], ["host", "upgrade"], ["host", "update"],
                     ["vm", "list", "--json"], ["vm", "list", "--help"], ["-h"], ["--version"]] {
            #expect(!UpdateCheck.shouldRunNotice(
                arguments: args, environment: cleanEnv, isStderrTTY: true, version: releaseVersion, executablePath: releaseExe), "\(args)")
        }
        #expect(!UpdateCheck.shouldRunNotice(
            arguments: ["vm", "list"], environment: cleanEnv, isStderrTTY: false, version: releaseVersion, executablePath: releaseExe))
        #expect(!UpdateCheck.shouldRunNotice(
            arguments: ["vm", "list"], environment: ["TERM": "dumb"], isStderrTTY: true, version: releaseVersion, executablePath: releaseExe))
        #expect(!UpdateCheck.shouldRunNotice(
            arguments: ["vm", "list"], environment: ["TERM": "xterm", "GLOV_SKIP_UPDATE_CHECK": "1"], isStderrTTY: true,
            version: releaseVersion, executablePath: releaseExe))
        #expect(!UpdateCheck.shouldRunNotice(
            arguments: ["vm", "list"], environment: cleanEnv, isStderrTTY: true, version: "dev", executablePath: releaseExe))
        #expect(!UpdateCheck.shouldRunNotice(
            arguments: ["vm", "list"], environment: cleanEnv, isStderrTTY: true, version: releaseVersion,
            executablePath: "/repo/.build/release/glov"))

        // Notice throttling: offline fails silently without consuming the 24h throttle; success caches for 24h.
        let dir = try shortTempDir()
        defer { try? FileManager.default.removeItem(atPath: dir) }
        let statePath = dir + "/update-check.json"
        let layout = SelfUpgrade.InstallLayout.releaseBundle(directory: "/Users/me/.local/opt/glov")

        let offline = FakeFetcher(.failure(SelfUpgradeError("offline")))
        let failedNotice = await UpdateCheck.checkNotice(
            currentVersion: releaseVersion, layout: layout, statePath: statePath, now: 1_000_000, fetcher: offline)
        #expect(failedNotice == nil && !FileManager.default.fileExists(atPath: statePath))

        let newerFetcher = FakeFetcher(.success(.init(tagName: "v0.4.0", htmlURL: "https://example.test/r", assets: [])))
        let first = await UpdateCheck.checkNotice(
            currentVersion: releaseVersion, layout: layout, statePath: statePath, now: 1_000_000, fetcher: newerFetcher)
        #expect(first == "Update available: glov v0.4.0 (current 0.3.0) — run 'glov host upgrade'")
        #expect(newerFetcher.calls.withLock { $0 } == 1)

        // Within 24h, cached notice is still shown without another network call.
        let cached = await UpdateCheck.checkNotice(
            currentVersion: releaseVersion, layout: layout, statePath: statePath, now: 1_000_000 + 3600, fetcher: newerFetcher)
        #expect(cached == first && newerFetcher.calls.withLock { $0 } == 1)

        // glov agent prints the last check's answer, however old, without asking.
        let agent = UpdateCheck.cachedNotice(currentVersion: releaseVersion, layout: layout, statePath: statePath)
        #expect(agent == first && newerFetcher.calls.withLock { $0 } == 1)
        #expect(UpdateCheck.cachedNotice(currentVersion: "0.4.0", layout: layout, statePath: statePath) == nil)
        #expect(UpdateCheck.cachedNotice(currentVersion: releaseVersion, layout: layout, statePath: dir + "/none.json") == nil)

        // Once current matches latestSeen, cached notice stops showing.
        let afterUpgrade = await UpdateCheck.checkNotice(
            currentVersion: "0.4.0+v0.4.0", layout: layout, statePath: statePath, now: 1_000_000 + 3600, fetcher: newerFetcher)
        #expect(afterUpgrade == nil && newerFetcher.calls.withLock { $0 } == 1)

        // After 24h, another fetch runs and formats Homebrew hint appropriately.
        let brew = await UpdateCheck.checkNotice(
            currentVersion: releaseVersion, layout: .homebrew(path: "/opt/homebrew/Cellar/glov/0.3.0/bin/glov"),
            statePath: statePath, now: 1_000_000 + UpdateCheck.interval + 1, fetcher: newerFetcher)
        #expect(brew == "Update available: glov v0.4.0 (current 0.3.0) — run 'brew upgrade glov'")
        #expect(newerFetcher.calls.withLock { $0 } == 2)
    }

    @Test(.timeLimit(.minutes(1)))
    func cliHostUpgradeHelpAndSourceBuildGuard() async throws {
        let home = GlovHome(path: try shortTempDir())
        defer { try? FileManager.default.removeItem(atPath: home.path) }

        let help = try await runglov(["host", "upgrade", "--help"], home: home)
        #expect(help.status == 0 && help.out.contains("--check") && help.out.contains("--no-install") && help.out.contains("--json"))
        let aliasHelp = try await runglov(["host", "update", "--help"], home: home)
        #expect(aliasHelp.status == 0 && aliasHelp.out == help.out)

        let refused = try await runglov(["host", "upgrade", "--json"], home: home)
        #expect(refused.status != 0 && refused.out.contains("\"status\"") && refused.out.contains("error"))
    }
}
