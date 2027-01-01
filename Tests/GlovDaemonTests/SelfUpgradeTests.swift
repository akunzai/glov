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

/// An installed bundle with a link to it, as ~/.local/bin/glov is, and a release archive to upgrade it with.
private struct UpgradeFixture {
    let root: String
    var installDir: String { root + "/opt/glov" }
    let name = "glov-0.4.0-macos-arm64"
    let archive: SelfUpgrade.Archive

    /// `complete`: whether the archive holds everything a release does.
    init(complete: Bool = true) async throws {
        root = try shortTempDir()
        let fm = FileManager.default
        func write(_ text: String, _ path: String) throws {
            try fm.createDirectory(atPath: (path as NSString).deletingLastPathComponent, withIntermediateDirectories: true)
            try Data(text.utf8).write(to: URL(fileURLWithPath: path))
            try fm.setAttributes([.posixPermissions: 0o755], ofItemAtPath: path)
        }
        try write("old", root + "/opt/glov/glov")
        try fm.createDirectory(atPath: root + "/bin", withIntermediateDirectories: true)
        try fm.createSymbolicLink(atPath: root + "/bin/glov", withDestinationPath: root + "/opt/glov/glov")
        let files = ["glov", "glovd", "glov-image", "guest-services/linux-arm64/manifest.json", "guest-services/windows-arm64/manifest.json"]
        for file in complete ? files : ["glov"] { try write("new", root + "/build/" + name + "/" + file) }
        let tar = Process()
        tar.executableURL = URL(fileURLWithPath: "/usr/bin/tar")
        tar.arguments = ["-C", root + "/build", "-czf", root + "/archive", name]
        try await runToExit(tar)
        let data = try Data(contentsOf: URL(fileURLWithPath: root + "/archive"))
        let digest = SHA256.hash(data: data).map { String(format: "%02x", $0) }.joined()
        archive = .init(data: data, name: name + ".tar.gz", sha256Text: "\(digest)  \(name).tar.gz\n")
    }

    func cleanup() {
        chmod(root + "/opt", 0o755)
        try? FileManager.default.removeItem(atPath: root)
    }

    /// What ~/.local/bin/glov runs.
    var linked: String? { try? String(contentsOfFile: root + "/bin/glov", encoding: .utf8) }
    /// What is beside the bundle: nothing is to stay behind.
    var beside: [String] { (try? FileManager.default.contentsOfDirectory(atPath: root + "/opt")) ?? [] }

    func upgrade(_ archive: SelfUpgrade.Archive? = nil, install: SelfUpgrade.GlovdInstaller?) async throws -> SelfUpgrade.GlovdInstall? {
        try await SelfUpgrade.replaceBundle(
            in: installDir, with: archive ?? self.archive, retry: "glov host upgrade --version v0.4.0 --no-install", installGlovd: install)
    }
}

@Suite(.timeLimit(.minutes(1))) struct BundleReplacementTests {
    private func failure(_ body: () async throws -> Void) async -> String {
        do { try await body() } catch { return "\(error)" }
        Issue.record("no failure")
        return ""
    }

    @Test func aFolderWithOtherProgramsIsNotReplaced() async throws {
        let f = try await UpgradeFixture()
        defer { f.cleanup() }
        try Data("mine".utf8).write(to: URL(fileURLWithPath: f.installDir + "/my-script"))
        #expect(await failure { _ = try await f.upgrade { _ in Issue.record("glovd installed"); return .init(verdict: .ready, output: "") } }.contains("my-script"))
        #expect(FileManager.default.fileExists(atPath: f.installDir + "/my-script"))
    }

    @Test(arguments: [DaemonInstall.Verdict.ready, .vmsNotBack])
    func theBundleIsReplacedOnceTheNewGlovdRuns(_ verdict: DaemonInstall.Verdict) async throws {
        let f = try await UpgradeFixture()
        defer { f.cleanup() }
        let install = try await f.upgrade { bundle in
            // The new release installs its own glovd while the old bundle is still in place.
            #expect(f.linked == "old")
            #expect(FileManager.default.contents(atPath: bundle + "/glovd") == Data("new".utf8))
            #expect(FileManager.default.isExecutableFile(atPath: bundle + "/glov"))
            return .init(verdict: verdict, output: "lin start: failed")
        }
        #expect(install?.verdict == verdict && install?.output == "lin start: failed")
        #expect(f.linked == "new" && f.beside == ["glov"])
        #expect(FileManager.default.fileExists(atPath: f.installDir + "/guest-services/linux-arm64/manifest.json"))
    }

    @Test func withoutAnInstallOnlyTheBundleIsReplaced() async throws {
        let f = try await UpgradeFixture()
        defer { f.cleanup() }
        #expect(try await f.upgrade(install: nil) == nil)
        #expect(f.linked == "new" && f.beside == ["glov"])
    }

    @Test func aBadArchiveChangesNothing() async throws {
        let f = try await UpgradeFixture(), incomplete = try await UpgradeFixture(complete: false)
        defer { f.cleanup(); incomplete.cleanup() }
        var wrong = f.archive
        wrong.sha256Text = String(repeating: "a", count: 64) + "  \(wrong.name)\n"
        for archive in [wrong, incomplete.archive] {
            await #expect(throws: SelfUpgradeError.self) {
                _ = try await f.upgrade(archive) { _ in Issue.record("installed"); return .init(verdict: .ready, output: "") }
            }
            #expect(f.linked == "old" && f.beside == ["glov"])
        }
    }

    @Test func whatAKilledUpgradeLeftIsRemovedAndARunningOneIsNot() async throws {
        let f = try await UpgradeFixture()
        defer { f.cleanup() }
        let fm = FileManager.default
        for name in ["killed", "older1", "recent"] {
            try fm.createDirectory(atPath: f.root + "/opt/.glov-upgrade-\(name)/stage", withIntermediateDirectories: true)
        }
        try Data().write(to: URL(fileURLWithPath: f.root + "/opt/.glov-upgrade-killed/lock"))
        // Releases before the lock leave no way to tell but the age.
        try fm.setAttributes([.modificationDate: Date(timeIntervalSinceNow: -2 * 86400)], ofItemAtPath: f.root + "/opt/.glov-upgrade-older1")
        _ = try await f.upgrade { _ in
            let mine = f.beside.filter { $0 != "glov" && $0 != ".glov-upgrade-recent" }
            #expect(mine.count == 1)
            _ = try await f.upgrade(install: nil)
            #expect(f.beside.contains(mine[0]), "another upgrade took it away")
            return .init(verdict: .ready, output: "")
        }
        #expect(f.beside.sorted() == [".glov-upgrade-recent", "glov"])
    }

    @Test func aGlovdThatWasNotInstalledKeepsTheOldBundle() async throws {
        let f = try await UpgradeFixture()
        defer { f.cleanup() }
        let message = await failure { _ = try await f.upgrade { _ in .init(verdict: .failed, output: "no space\n") } }
        #expect(message.contains("not upgraded") && message.contains("no space"), "\(message)")
        #expect(f.linked == "old" && f.beside == ["glov"])
    }

    @Test func aBundleThatCannotBeReplacedSaysHowToFinishAndRunningItAgainDoes() async throws {
        let f = try await UpgradeFixture()
        defer { f.cleanup() }
        let message = await failure {
            _ = try await f.upgrade { _ in
                chmod(f.root + "/opt", 0o555)
                return .init(verdict: .ready, output: "")
            }
        }
        #expect(message.contains("glovd is upgraded") && message.contains("glov host upgrade --version v0.4.0 --no-install"), "\(message)")
        #expect(f.linked == "old")

        chmod(f.root + "/opt", 0o755)
        // The old glov is still the one that runs, so it does not take itself for up to date.
        let release = SelfUpgrade.ReleaseInfo(tagName: "v0.4.0", htmlURL: "", assets: [])
        #expect(SelfUpgrade.buildCheckResult(currentVersion: "0.3.0+v0.3.0", release: release, pinned: true).updateAvailable)
        _ = try await f.upgrade(install: nil)
        // With the directory the first run could not remove.
        #expect(f.linked == "new" && f.beside == ["glov"], "\(f.beside)")
    }

    @Test func aNewGlovdThatDoesNotAnswerIsNotCalledAMissedUpgrade() async throws {
        let f = try await UpgradeFixture()
        defer { f.cleanup() }
        let message = await failure { _ = try await f.upgrade { _ in .init(verdict: .failed, output: "silent", replaced: true) } }
        #expect(message.contains("glovd was replaced") && message.contains("--no-install") && !message.contains("not upgraded"), "\(message)")
        #expect(f.linked == "old" && f.beside == ["glov"])
    }

    /// A release before exit code 3 exits 1 both when it installed nothing and when a VM did not come back.
    @Test(arguments: [(0, false, true, 0), (3, true, true, 3), (1, false, true, 1), (1, true, true, 3), (1, true, false, 1), (15, true, true, 1)]
        as [(Int32, Bool, Bool, Int32)])
    func theVerdictOfAnInstallThatRanAsAProcess(_ code: Int32, _ replaced: Bool, _ answers: Bool, _ verdict: Int32) async throws {
        let home = GlovHome(path: try shortTempDir())
        defer { try? FileManager.default.removeItem(atPath: home.path) }
        let glovd = URL(fileURLWithPath: LaunchAgent.installedExecutable(home: home))
        try FileManager.default.createDirectory(at: glovd.deletingLastPathComponent(), withIntermediateDirectories: true)
        try Data("old".utf8).write(to: glovd)
        let got = try await DaemonInstall.Verdict.ofInstall(in: home, answers: { answers }) {
            if replaced { try Data("new".utf8).write(to: glovd, options: .atomic) }
            return code
        }
        #expect(got.verdict.rawValue == verdict && got.replaced == replaced)
    }
}
