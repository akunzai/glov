import ArgumentParser
import Foundation
import GlovCore
import GlovDaemonAPI

struct UpgradeCommand: AsyncParsableCommand {
    static let configuration = CommandConfiguration(
        commandName: "upgrade",
        abstract: "Check for newer glov releases or upgrade the installed release bundle and reload glovd.",
        discussion: """
            Queries GitHub Releases directly over HTTPS (no gh CLI required), verifies the release archive's SHA-256 \
            digest before unpacking, swaps the bundle atomically, and runs the new 'glov host install' to reload glovd \
            and update idle Guest Services.

            Source builds (under .build/ or untagged development builds) and Homebrew installs are never overwritten; \
            --check still reports whether a newer release exists. Set GLOV_SKIP_UPDATE_CHECK=1 to silence the daily \
            interactive terminal notice, which glov claude, codex and agy print before their session.
            """,
        aliases: ["update"])

    @Flag(help: "Only check whether a newer release is available.") var check = false
    @Option(help: "Install or check a specific release tag (e.g. v0.4.0).") var version: String?
    @Flag(help: "Reinstall even when already on the target version.") var force = false
    @Flag(help: "Show the upgrade plan without downloading or replacing files.") var dryRun = false
    @Flag(help: "Print machine-readable JSON.") var json = false
    @Flag(name: .shortAndLong, help: "Do not ask before interrupting running VMs and work.") var yes = false
    @Flag(help: "Replace the release bundle without running 'glov host install'.") var noInstall = false
    @Flag(help: "Leave the Linux VMs that were running stopped when reloading glovd.") var noRestart = false
    @Flag(help: "Do not update outdated Guest Services after reloading glovd.") var noGuestUpdate = false

    static func resolvedExecutablePath() -> String {
        URL(fileURLWithPath: Bundle.main.executablePath ?? CommandLine.arguments[0]).resolvingSymlinksInPath().path
    }

    func run() async throws {
        do {
            try await execute()
        } catch let e as ExitCode {
            throw e
        } catch {
            if json {
                try? printJSON(["status": "error", "error": "\(error)"])
            } else {
                FileHandle.standardError.write(Data("glov: \(error)\n".utf8))
            }
            throw ExitCode.failure
        }
    }

    private func execute() async throws {
        guard remoteDaemon == nil else {
            throw SelfUpgradeError("glov host upgrade only runs on the local host (omit --remote)")
        }

        let currentVersion = GlovVersion.string
        let exePath = Self.resolvedExecutablePath()
        let layout = SelfUpgrade.classifyInstall(executablePath: exePath, version: currentVersion)

        let installDir: String?
        if case .releaseBundle(let dir) = layout {
            installDir = dir
        } else {
            installDir = nil
        }

        if !check {
            switch layout {
            case .sourceBuild(let path):
                throw SelfUpgradeError("glov is running from a development build (\(path)); rebuild with tools/build.sh instead of upgrading in place")
            case .homebrew(let path):
                throw SelfUpgradeError("Homebrew manages this copy of glov (\(path)); run 'brew upgrade glov' instead")
            case .releaseBundle:
                break
            }
        }

        let fetcher = SelfUpgrade.GitHubReleaseFetcher(userAgent: "glov/\(currentVersion)")
        let release = try await fetcher.fetchRelease(tag: version, timeout: 15)
        var result = SelfUpgrade.buildCheckResult(currentVersion: currentVersion, release: release, pinned: version != nil)
        result.installDir = installDir

        if version == nil {
            UpdateCheck.saveState(.init(lastCheck: Date().timeIntervalSince1970, latestSeen: result.latestVersion), to: UpdateCheck.statePath())
        }

        if check {
            result.status = result.updateAvailable ? "update_available" : "up_to_date"
            if json {
                try printJSON(result)
            } else {
                printCheckSummary(result, layout: layout, pinned: version != nil)
            }
            return
        }

        guard let targetDir = installDir else {
            throw SelfUpgradeError("cannot locate the release directory to replace")
        }

        if !result.updateAvailable && !force {
            result.status = "up_to_date"
            if json {
                try printJSON(result)
            } else {
                print("glov \(currentVersion) is already up to date (latest: \(result.latestTag)).")
            }
            return
        }

        guard let archiveName = result.assetName,
              let assetURLString = result.assetURL, let assetURL = URL(string: assetURLString),
              let checksumURLString = result.checksumURL, let checksumURL = URL(string: checksumURLString)
        else {
            let expected = SelfUpgrade.macOSArchiveName(version: result.latestVersion)
            throw SelfUpgradeError("release \(result.latestTag) has no \(expected) archive and .sha256 checksum")
        }

        if dryRun {
            result.status = "dry_run"
            if json {
                try printJSON(result)
            } else {
                print("Dry run: would upgrade glov \(currentVersion) -> \(result.latestTag)")
                print("  Target:   \(targetDir)")
                print("  Archive:  \(assetURLString)")
                if !noInstall { print("  Reload:   \(targetDir)/glov host install --yes") }
            }
            return
        }

        if !noInstall {
            let impact = try? await DaemonReload.cli(GlovHome.resolve()).impact()
            if let impact, !impact.isEmpty, !yes {
                if json {
                    throw ProvisionError("\(impact.summary)\nNot upgrading without confirmation; rerun with --yes to proceed.")
                }
                let decision = DaemonReload.decide(impact, verb: "upgrading", yes: false, isTerminal: isatty(STDIN_FILENO) == 1) { question in
                    FileHandle.standardError.write(Data(question.utf8))
                    return readLine()
                }
                switch decision {
                case .proceed: break
                case .declined:
                    FileHandle.standardError.write(Data("nothing changed\n".utf8))
                    return
                case .refused(let message):
                    throw ProvisionError(message)
                }
            }
        }

        if !json {
            FileHandle.standardError.write(Data("Downloading \(archiveName) (\(result.latestTag))...\n".utf8))
        }
        let checksumData = try await fetcher.download(url: checksumURL, timeout: 30)
        let sha256Text = String(decoding: checksumData, as: UTF8.self)
        let archiveData = try await fetcher.download(url: assetURL, timeout: 180)

        let backupDir = try await Blocking.run {
            try SelfUpgrade.stageAndSwapBundle(
                archiveData: archiveData, archiveName: archiveName, sha256Text: sha256Text, installDir: targetDir)
        }

        if !noInstall {
            var args = ["host", "install", "--yes"]
            if noRestart { args.append("--no-restart") }
            if noGuestUpdate { args.append("--no-guest-update") }
            let status: Int32
            let failureOutput: String
            do {
                (status, failureOutput) = try await runInstaller(executable: targetDir + "/glov", arguments: args, quiet: json)
            } catch {
                throw SelfUpgradeError("replaced bundle in \(targetDir) (previous bundle kept at \(backupDir)), but running 'glov host install' failed: \(error)")
            }
            guard status == 0 else {
                let tail = failureOutput.trimmingCharacters(in: .whitespacesAndNewlines)
                throw SelfUpgradeError(
                    "replaced bundle in \(targetDir) (previous bundle kept at \(backupDir)), but 'glov host install' exited \(status)"
                        + (tail.isEmpty ? "" : ": \(tail)"))
            }
        }
        try? FileManager.default.removeItem(atPath: backupDir)

        result.status = "upgraded"
        if json {
            try printJSON(result)
        } else {
            print("Upgraded glov to \(result.latestTag) in \(targetDir).")
            if noInstall {
                print("Skipped 'glov host install'; run it manually to reload glovd.")
            }
        }
    }

    private func printCheckSummary(_ result: SelfUpgrade.CheckResult, layout: SelfUpgrade.InstallLayout, pinned: Bool) {
        print("Current version: \(result.currentVersion)")
        print((pinned ? "Target release:  " : "Latest release:  ") + result.latestTag)
        if result.updateAvailable {
            print("Update available: \(result.currentVersion) -> \(result.latestTag)")
            switch layout {
            case .homebrew: print("Run 'brew upgrade glov' to upgrade.")
            case .sourceBuild: print("Running from a source/dev build; rebuild with tools/build.sh.")
            case .releaseBundle: print("Run 'glov host upgrade' to install.")
            }
        } else {
            print("glov is up to date.")
        }
    }

    private func printJSON(_ value: some Encodable) throws {
        let encoder = JSONEncoder()
        encoder.outputFormatting = [.prettyPrinted, .sortedKeys]
        let data = try encoder.encode(value)
        print(String(decoding: data, as: UTF8.self))
    }

    private func runInstaller(executable: String, arguments: [String], quiet: Bool) async throws -> (Int32, String) {
        try await Blocking.run {
            let p = Process()
            p.executableURL = URL(fileURLWithPath: executable)
            p.arguments = arguments
            let out = Pipe()
            if quiet {
                p.standardOutput = out
                p.standardError = out
            }
            let exited = DispatchSemaphore(value: 0)
            p.terminationHandler = { _ in exited.signal() }
            try p.run()
            let data = quiet ? out.fileHandleForReading.readDataToEndOfFile() : Data()
            exited.wait()
            return (p.terminationStatus, String(decoding: data, as: UTF8.self))
        }
    }
}
