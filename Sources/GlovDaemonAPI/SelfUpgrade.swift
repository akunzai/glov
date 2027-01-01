import CryptoKit
import Foundation
import GlovCore

public struct SelfUpgradeError: Error, Equatable, CustomStringConvertible {
    public var description: String
    public init(_ description: String) { self.description = description }
}

/// Checks GitHub Releases for newer glov archives, verifies SHA-256 checksums, and atomically replaces a release bundle.
public enum SelfUpgrade {
    public static let defaultRepo = "akunzai/glov"
    public static let defaultAPIBase = "https://api.github.com"

    public struct Semver: Equatable, Comparable, Sendable {
        public var major: Int
        public var minor: Int
        public var patch: Int
        public var prerelease: [String]

        public init(major: Int, minor: Int, patch: Int, prerelease: [String] = []) {
            self.major = major
            self.minor = minor
            self.patch = patch
            self.prerelease = prerelease
        }

        public static func parse(_ raw: String) -> Semver? {
            var s = raw.trimmingCharacters(in: .whitespacesAndNewlines)
            if s.hasPrefix("v") { s.removeFirst() }
            if let plus = s.firstIndex(of: "+") { s = String(s[..<plus]) }
            let dashParts = s.split(separator: "-", maxSplits: 1, omittingEmptySubsequences: false)
            let coreParts = dashParts[0].split(separator: ".", omittingEmptySubsequences: false)
            guard coreParts.count == 3,
                  coreParts.allSatisfy({ !$0.isEmpty && $0.allSatisfy(\.isNumber) }),
                  let major = Int(coreParts[0]),
                  let minor = Int(coreParts[1]),
                  let patch = Int(coreParts[2])
            else { return nil }
            var prerelease: [String] = []
            if dashParts.count == 2 {
                let ids = dashParts[1].split(separator: ".", omittingEmptySubsequences: false)
                guard !ids.isEmpty, ids.allSatisfy({ !$0.isEmpty }) else { return nil }
                prerelease = ids.map(String.init)
            }
            return Semver(major: major, minor: minor, patch: patch, prerelease: prerelease)
        }

        public static func < (lhs: Semver, rhs: Semver) -> Bool {
            if lhs.major != rhs.major { return lhs.major < rhs.major }
            if lhs.minor != rhs.minor { return lhs.minor < rhs.minor }
            if lhs.patch != rhs.patch { return lhs.patch < rhs.patch }
            if lhs.prerelease.isEmpty != rhs.prerelease.isEmpty {
                return !lhs.prerelease.isEmpty  // prerelease < release
            }
            for (a, b) in zip(lhs.prerelease, rhs.prerelease) where a != b {
                let na = Int(a), nb = Int(b)
                switch (na, nb) {
                case (.some(let x), .some(let y)): return x < y
                case (.some, .none): return true
                case (.none, .some): return false
                case (.none, .none): return a < b
                }
            }
            return lhs.prerelease.count < rhs.prerelease.count
        }

        public static func isNewer(_ candidate: String, than current: String) -> Bool {
            guard let c = parse(candidate), let cur = parse(current) else { return false }
            return c > cur
        }
    }

    public static func normalizedVersion(_ raw: String) -> String {
        var s = raw.trimmingCharacters(in: .whitespacesAndNewlines)
        if s.hasPrefix("v") { s.removeFirst() }
        if let plus = s.firstIndex(of: "+") { s = String(s[..<plus]) }
        return s
    }

    /// True for untagged development builds (`dev`, `-dirty`, or `+commit` metadata that is not the release tag itself).
    public static func isDevBuild(version: String) -> Bool {
        let trimmed = version.trimmingCharacters(in: .whitespacesAndNewlines)
        if trimmed.isEmpty || trimmed == "dev" || trimmed.contains("-dirty") { return true }
        guard Semver.parse(trimmed) != nil else { return true }
        if let plus = trimmed.firstIndex(of: "+") {
            let meta = String(trimmed[trimmed.index(after: plus)...])
            let norm = normalizedVersion(trimmed)
            if meta != norm && meta != "v\(norm)" { return true }
        }
        return false
    }

    public enum InstallLayout: Equatable, Sendable {
        case releaseBundle(directory: String)
        case sourceBuild(path: String)
        case homebrew(path: String)
    }

    public static func classifyInstall(executablePath: String, version: String) -> InstallLayout {
        let components = URL(fileURLWithPath: executablePath).standardized.pathComponents
        if components.contains("Cellar") {
            return .homebrew(path: executablePath)
        }
        if components.contains(".build") || isDevBuild(version: version) {
            return .sourceBuild(path: executablePath)
        }
        return .releaseBundle(directory: (executablePath as NSString).deletingLastPathComponent)
    }

    /// What a release's folder holds; package.sh makes it.
    static let bundleContents: Set<String> = ["glov", "glovd", "glov-image", "guest-services", "LICENSE", "THIRD_PARTY_NOTICES.md", ".DS_Store"]

    /// Refuses a folder that holds more than a release: an upgrade replaces it whole.
    public static func requireOwnFolder(_ directory: String) throws {
        let others = try FileManager.default.contentsOfDirectory(atPath: directory).filter { !bundleContents.contains($0) }.sorted()
        guard others.isEmpty else {
            throw SelfUpgradeError(
                "an upgrade replaces \(directory) whole, and it holds other files too (\(others.prefix(3).joined(separator: ", "))\(others.count > 3 ? ", …" : "")). "
                    + "Move glov's own files to a folder of their own, such as ~/.local/opt/glov, and link glov from there; then upgrade")
        }
    }

    public struct ReleaseAsset: Codable, Equatable, Sendable {
        public var name: String
        public var browserDownloadURL: String
        public var size: Int

        enum CodingKeys: String, CodingKey {
            case name
            case browserDownloadURL = "browser_download_url"
            case size
        }

        public init(name: String, browserDownloadURL: String, size: Int) {
            self.name = name
            self.browserDownloadURL = browserDownloadURL
            self.size = size
        }
    }

    public struct ReleaseInfo: Codable, Equatable, Sendable {
        public var tagName: String
        public var htmlURL: String
        public var body: String?
        public var assets: [ReleaseAsset]

        enum CodingKeys: String, CodingKey {
            case tagName = "tag_name"
            case htmlURL = "html_url"
            case body
            case assets
        }

        public init(tagName: String, htmlURL: String, body: String? = nil, assets: [ReleaseAsset]) {
            self.tagName = tagName
            self.htmlURL = htmlURL
            self.body = body
            self.assets = assets
        }
    }

    public struct CheckResult: Codable, Equatable, Sendable {
        public var currentVersion: String
        public var latestVersion: String
        public var latestTag: String
        public var updateAvailable: Bool
        public var assetName: String?
        public var assetURL: String?
        public var assetSize: Int?
        public var checksumURL: String?
        public var htmlURL: String
        public var status: String?
        public var installDir: String?
        /// Set when the upgrade went through but a VM is not back (exit code 3): what `glov host install` printed.
        public var warning: String?

        enum CodingKeys: String, CodingKey {
            case currentVersion = "current_version"
            case latestVersion = "latest_version"
            case latestTag = "latest_tag"
            case updateAvailable = "update_available"
            case assetName = "asset_name"
            case assetURL = "asset_url"
            case assetSize = "asset_size"
            case checksumURL = "checksum_url"
            case htmlURL = "html_url"
            case status
            case installDir = "install_dir"
            case warning
        }

        public init(
            currentVersion: String, latestVersion: String, latestTag: String, updateAvailable: Bool,
            assetName: String? = nil, assetURL: String? = nil, assetSize: Int? = nil, checksumURL: String? = nil,
            htmlURL: String, status: String? = nil, installDir: String? = nil
        ) {
            self.currentVersion = currentVersion
            self.latestVersion = latestVersion
            self.latestTag = latestTag
            self.updateAvailable = updateAvailable
            self.assetName = assetName
            self.assetURL = assetURL
            self.assetSize = assetSize
            self.checksumURL = checksumURL
            self.htmlURL = htmlURL
            self.status = status
            self.installDir = installDir
        }
    }

    public static func macOSArchiveName(version: String) -> String {
        "glov-\(normalizedVersion(version))-macos-arm64.tar.gz"
    }

    public static func macOSChecksumName(version: String) -> String {
        macOSArchiveName(version: version) + ".sha256"
    }

    public static func buildCheckResult(currentVersion: String, release: ReleaseInfo, pinned: Bool) -> CheckResult {
        let latestTag = release.tagName.trimmingCharacters(in: .whitespacesAndNewlines)
        let latestVersion = normalizedVersion(latestTag)
        let archiveName = macOSArchiveName(version: latestVersion)
        let checksumName = macOSChecksumName(version: latestVersion)
        let asset = release.assets.first { $0.name == archiveName }
        let checksum = release.assets.first { $0.name == checksumName }
        let currentNorm = normalizedVersion(currentVersion)
        let updateAvailable = if pinned {
            !isDevBuild(version: currentVersion) ? latestVersion != currentNorm : true
        } else {
            Semver.isNewer(latestVersion, than: currentVersion)
        }
        return CheckResult(
            currentVersion: currentVersion,
            latestVersion: latestVersion,
            latestTag: latestTag,
            updateAvailable: updateAvailable,
            assetName: asset?.name,
            assetURL: asset?.browserDownloadURL,
            assetSize: asset?.size,
            checksumURL: checksum?.browserDownloadURL,
            htmlURL: release.htmlURL
        )
    }

    public protocol ReleaseFetcher: Sendable {
        func fetchRelease(tag: String?, timeout: TimeInterval) async throws -> ReleaseInfo
        func download(url: URL, timeout: TimeInterval) async throws -> Data
    }

    public struct GitHubReleaseFetcher: ReleaseFetcher {
        public var repo: String
        public var apiBase: String
        public var userAgent: String
        public var token: String?

        public init(
            repo: String = SelfUpgrade.defaultRepo,
            apiBase: String = SelfUpgrade.defaultAPIBase,
            userAgent: String = "glov",
            environment: [String: String] = ProcessInfo.processInfo.environment
        ) {
            self.repo = repo
            self.apiBase = apiBase.hasSuffix("/") ? String(apiBase.dropLast()) : apiBase
            self.userAgent = userAgent
            let candidate = environment["GITHUB_TOKEN"].flatMap { $0.isEmpty ? nil : $0 }
                ?? environment["GH_TOKEN"].flatMap { $0.isEmpty ? nil : $0 }
            self.token = candidate
        }

        public init(repo: String = SelfUpgrade.defaultRepo, apiBase: String = SelfUpgrade.defaultAPIBase, userAgent: String = "glov", token: String?) {
            self.repo = repo
            self.apiBase = apiBase.hasSuffix("/") ? String(apiBase.dropLast()) : apiBase
            self.userAgent = userAgent
            self.token = token
        }

        public func fetchRelease(tag: String?, timeout: TimeInterval) async throws -> ReleaseInfo {
            let path: String
            if let tag, !tag.isEmpty {
                let normalizedTag = tag.hasPrefix("v") ? tag : "v\(tag)"
                let encoded = normalizedTag.addingPercentEncoding(withAllowedCharacters: .urlPathAllowed) ?? normalizedTag
                path = "/repos/\(repo)/releases/tags/\(encoded)"
            } else {
                path = "/repos/\(repo)/releases/latest"
            }
            guard let url = URL(string: apiBase + path) else {
                throw SelfUpgradeError("invalid release URL: \(apiBase + path)")
            }
            var request = URLRequest(url: url, timeoutInterval: timeout)
            request.setValue(userAgent, forHTTPHeaderField: "User-Agent")
            request.setValue("application/vnd.github+json", forHTTPHeaderField: "Accept")
            if let token, !token.isEmpty {
                request.setValue("Bearer \(token)", forHTTPHeaderField: "Authorization")
            }

            let session = URLSession(configuration: .ephemeral)
            defer { session.finishTasksAndInvalidate() }
            let (data, response) = try await session.data(for: request)
            guard let http = response as? HTTPURLResponse else {
                throw SelfUpgradeError("unexpected response from \(url.absoluteString)")
            }
            switch http.statusCode {
            case 200:
                return try JSONDecoder().decode(ReleaseInfo.self, from: data)
            case 404:
                throw SelfUpgradeError("release not found: \(tag ?? "latest")")
            case 403, 429:
                throw SelfUpgradeError("GitHub API rate limit exceeded; set GITHUB_TOKEN or GH_TOKEN and try again")
            default:
                throw SelfUpgradeError("GitHub API returned HTTP \(http.statusCode)")
            }
        }

        /// Downloads a release asset or checksum file without sending any GitHub token (redirects may go to another host).
        public func download(url: URL, timeout: TimeInterval) async throws -> Data {
            var request = URLRequest(url: url, timeoutInterval: timeout)
            request.setValue(userAgent, forHTTPHeaderField: "User-Agent")
            let session = URLSession(configuration: .ephemeral)
            defer { session.finishTasksAndInvalidate() }
            let (data, response) = try await session.data(for: request)
            guard let http = response as? HTTPURLResponse else {
                throw SelfUpgradeError("unexpected response from \(url.absoluteString)")
            }
            guard http.statusCode == 200 else {
                throw SelfUpgradeError("download of \(url.lastPathComponent) failed (HTTP \(http.statusCode))")
            }
            return data
        }
    }

    public static func verifySHA256(archiveData: Data, archiveName: String, sha256Text: String) throws {
        let checksums = WindowsMedia.checksums(sha256Text)
        guard let expected = checksums[archiveName] else {
            throw SelfUpgradeError("checksum file lists no SHA-256 for \(archiveName)")
        }
        let actual = SHA256.hash(data: archiveData).map { String(format: "%02x", $0) }.joined()
        guard actual == expected else {
            throw SelfUpgradeError("SHA-256 mismatch for \(archiveName): expected \(expected), got \(actual)")
        }
    }

    /// A downloaded release archive and the text of its .sha256 file.
    public struct Archive: Sendable {
        public var data: Data
        public var name: String
        public var sha256Text: String
        public init(data: Data, name: String, sha256Text: String) {
            self.data = data; self.name = name; self.sha256Text = sha256Text
        }
    }

    /// How the new release's `glov host install` ended, and what it printed if that was not shown.
    public struct GlovdInstall: Equatable, Sendable {
        public var verdict: DaemonInstall.Verdict
        public var output: String
        /// Whether the new glovd is in place, which after `failed` does not answer.
        public var replaced: Bool
        public init(verdict: DaemonInstall.Verdict, output: String, replaced: Bool = false) {
            self.verdict = verdict; self.output = output; self.replaced = replaced
        }
    }

    /// Installs glovd from the unpacked release in `bundle`.
    public typealias GlovdInstaller = (_ bundle: String) async throws -> GlovdInstall

    /// Unpacks and checks `archive` beside `installDir`, installs its glovd, and only then puts it in place of
    /// `installDir`: a glovd that was not installed leaves the old bundle, which belongs to the glovd still running.
    /// `retry` is the command that finishes an upgrade whose bundle could not be replaced.
    public static func replaceBundle(
        in installDir: String, with archive: Archive, retry: String, installGlovd: GlovdInstaller?
    ) async throws -> GlovdInstall? {
        try requireOwnFolder(installDir)
        let (workspace, lock) = try await Blocking.run {
            removeAbandoned(beside: installDir)
            return try stage(archive, beside: installDir)
        }
        defer {
            try? FileManager.default.removeItem(atPath: workspace)
            close(lock)
        }
        let bundle = workspace + "/stage"
        let install: GlovdInstall?
        do { install = try await installGlovd?(bundle) } catch {
            throw SelfUpgradeError("glov was not upgraded: cannot run the new release's 'glov host install': \(error)")
        }
        let output = install.map { $0.output.trimmingCharacters(in: .whitespacesAndNewlines) } ?? ""
        let detail = output.isEmpty ? "" : ": \(output)"
        if let install, install.verdict == .failed, install.replaced {
            throw SelfUpgradeError(
                "glovd was replaced but does not answer yet, and glov is still the old one. Once 'glov vm list' answers, run '\(retry)' to finish\(detail)")
        }
        if install?.verdict == .failed { throw SelfUpgradeError("glov was not upgraded: the new release's 'glov host install' failed\(detail)") }
        do { try await Blocking.run { try swap(bundle, into: installDir) } } catch {
            guard install != nil else { throw error }
            throw SelfUpgradeError("glovd is upgraded, but glov is not: \(error). Solve that, then run '\(retry)' to finish\(detail)")
        }
        return install
    }

    private static let workspacePrefix = ".glov-upgrade-"

    /// Removes the directories of upgrades that were killed. One in use has its `lock` locked; releases before the lock
    /// leave none, and theirs count as abandoned after a day.
    private static func removeAbandoned(beside installDir: String) {
        let fm = FileManager.default
        let parent = (installDir as NSString).deletingLastPathComponent
        for name in (try? fm.contentsOfDirectory(atPath: parent)) ?? [] where name.hasPrefix(workspacePrefix) {
            let path = parent + "/" + name
            if fm.fileExists(atPath: path + "/lock") {
                let fd = open(path + "/lock", O_RDONLY | O_EXLOCK | O_NONBLOCK | O_CLOEXEC)
                guard fd >= 0 else { continue }
                try? fm.removeItem(atPath: path)
                close(fd)
            } else if rmdir(path) == 0 {
                continue  // emptied, but in a folder that could not be written to then
            } else if let modified = (try? fm.attributesOfItem(atPath: path))?[.modificationDate] as? Date, modified.timeIntervalSinceNow < -86400 {
                try? fm.removeItem(atPath: path)
            }
        }
    }

    /// Returns a new directory beside `installDir`, so that putting it in place is a rename, with the checked release in
    /// `stage`, and the descriptor that keeps it locked.
    private static func stage(_ archive: Archive, beside installDir: String) throws -> (workspace: String, lock: Int32) {
        try verifySHA256(archiveData: archive.data, archiveName: archive.name, sha256Text: archive.sha256Text)

        let fm = FileManager.default
        let parent = (installDir as NSString).deletingLastPathComponent
        guard fm.fileExists(atPath: installDir) else {
            throw SelfUpgradeError("install directory does not exist: \(installDir)")
        }
        var template = Array((parent + "/\(workspacePrefix)XXXXXX").utf8CString)
        guard let rawWorkspace = mkdtemp(&template) else {
            throw SelfUpgradeError("cannot create staging directory under \(parent)")
        }
        let workspace = String(cString: rawWorkspace)
        let lock = open(workspace + "/lock", O_CREAT | O_RDWR | O_EXLOCK | O_CLOEXEC, 0o600)
        do {
            guard lock >= 0 else { throw SelfUpgradeError("cannot lock \(workspace): \(String(cString: strerror(errno)))") }
            try unpack(archive, in: workspace)
        } catch {
            try? fm.removeItem(atPath: workspace)
            if lock >= 0 { close(lock) }
            throw error
        }
        return (workspace, lock)
    }

    private static func unpack(_ archive: Archive, in workspace: String) throws {
        let fm = FileManager.default
        let archivePath = workspace + "/" + archive.name
        let stageDir = workspace + "/stage"
        try archive.data.write(to: URL(fileURLWithPath: archivePath), options: .atomic)
        try fm.createDirectory(atPath: stageDir, withIntermediateDirectories: true)

        let tar = try Subprocess.run(
            "/usr/bin/tar", ["-xzf", archivePath, "-C", stageDir, "--strip-components", "1"], output: .discard)
        guard tar.status == 0 else {
            let detail = String(decoding: tar.errors, as: UTF8.self).trimmingCharacters(in: .whitespacesAndNewlines)
            throw SelfUpgradeError("tar failed (\(tar.status)): \(detail)")
        }

        for exe in ["glov", "glovd", "glov-image"] {
            let p = stageDir + "/" + exe
            guard fm.isExecutableFile(atPath: p) else {
                throw SelfUpgradeError("release archive is missing executable \(exe)")
            }
        }
        for manifest in ["guest-services/linux-arm64/manifest.json", "guest-services/windows-arm64/manifest.json"] {
            guard fm.fileExists(atPath: stageDir + "/" + manifest) else {
                throw SelfUpgradeError("release archive is missing \(manifest)")
            }
        }
    }

    private static func swap(_ bundle: String, into installDir: String) throws {
        let fm = FileManager.default
        let backupDir = installDir + ".backup-" + String(UUID().uuidString.prefix(8))
        do { try fm.moveItem(atPath: installDir, toPath: backupDir) } catch {
            throw SelfUpgradeError("cannot replace \(installDir): \(error.localizedDescription)")
        }
        do {
            try fm.moveItem(atPath: bundle, toPath: installDir)
        } catch {
            let kept = (try? fm.moveItem(atPath: backupDir, toPath: installDir)) == nil ? " (the previous one is in \(backupDir))" : ""
            throw SelfUpgradeError("cannot replace \(installDir): \(error.localizedDescription)\(kept)")
        }
        try? fm.removeItem(atPath: backupDir)
    }
}

/// Daily once-per-24h interactive terminal notice for newer `glov` releases. `glov agent` prints what the last check saw
/// before its session and checks again in the background; the other commands wait for the check and print it last.
public enum UpdateCheck {
    public static let interval: TimeInterval = 86_400
    public static let noticeTimeout: TimeInterval = 2.0

    public struct State: Codable, Equatable, Sendable {
        public var lastCheck: Double
        public var latestSeen: String

        enum CodingKeys: String, CodingKey {
            case lastCheck = "last_check"
            case latestSeen = "latest_seen"
        }

        public init(lastCheck: Double = 0, latestSeen: String = "") {
            self.lastCheck = lastCheck
            self.latestSeen = latestSeen
        }
    }

    public static func statePath(environment: [String: String] = ProcessInfo.processInfo.environment) -> String {
        MediaCache.root(environment: environment) + "/update-check.json"
    }

    public static func loadState(at path: String) -> State {
        guard let data = FileManager.default.contents(atPath: path),
              let state = try? JSONDecoder().decode(State.self, from: data)
        else { return State() }
        return state
    }

    public static func saveState(_ state: State, to path: String) {
        let fm = FileManager.default
        let dir = (path as NSString).deletingLastPathComponent
        try? fm.createDirectory(atPath: dir, withIntermediateDirectories: true)
        guard let data = try? JSONEncoder().encode(state) else { return }
        try? data.write(to: URL(fileURLWithPath: path), options: .atomic)
    }

    public static func skipRequested(environment: [String: String]) -> Bool {
        guard let raw = environment["GLOV_SKIP_UPDATE_CHECK"]?.trimmingCharacters(in: .whitespacesAndNewlines),
              !raw.isEmpty
        else { return false }
        let lower = raw.lowercased()
        return lower != "0" && lower != "false"
    }

    private static let allowedTopLevelCommands: Set<String> = [
        "vm", "share", "snapshot", "egress", "secret", "host", "version", "agent",
    ]

    public static func shouldRunNotice(
        arguments: [String],
        environment: [String: String],
        isStderrTTY: Bool,
        version: String,
        executablePath: String
    ) -> Bool {
        guard !skipRequested(environment: environment),
              isStderrTTY,
              environment["TERM"] != "dumb"
        else { return false }
        if case .sourceBuild = SelfUpgrade.classifyInstall(executablePath: executablePath, version: version) {
            return false
        }
        let helpOrMachineFlags: Set<String> = ["--json", "--help", "-h", "--version", "--experimental-dump-help"]
        if arguments.contains(where: { helpOrMachineFlags.contains($0) }) { return false }
        let positional = arguments.filter { !$0.hasPrefix("-") }
        guard let first = positional.first, allowedTopLevelCommands.contains(first) else { return false }
        if first == "host", positional.dropFirst().first == "upgrade" || positional.dropFirst().first == "update" {
            return false
        }
        return true
    }

    public static func formatNotice(latestVersion: String, currentVersion: String, layout: SelfUpgrade.InstallLayout) -> String {
        let current = SelfUpgrade.normalizedVersion(currentVersion)
        switch layout {
        case .homebrew:
            return "Update available: glov v\(latestVersion) (current \(current)) — run 'brew upgrade glov'"
        case .releaseBundle, .sourceBuild:
            return "Update available: glov v\(latestVersion) (current \(current)) — run 'glov host upgrade'"
        }
    }

    /// The notice for the release the last check saw, however long ago, without asking GitHub.
    public static func cachedNotice(currentVersion: String, layout: SelfUpgrade.InstallLayout, statePath: String) -> String? {
        let latest = loadState(at: statePath).latestSeen
        guard !latest.isEmpty, SelfUpgrade.Semver.isNewer(latest, than: currentVersion) else { return nil }
        return formatNotice(latestVersion: latest, currentVersion: currentVersion, layout: layout)
    }

    public static func checkNotice(
        currentVersion: String,
        layout: SelfUpgrade.InstallLayout,
        statePath: String,
        now: TimeInterval = Date().timeIntervalSince1970,
        fetcher: any SelfUpgrade.ReleaseFetcher
    ) async -> String? {
        let state = loadState(at: statePath)
        if state.lastCheck > 0, now - state.lastCheck < interval {
            return cachedNotice(currentVersion: currentVersion, layout: layout, statePath: statePath)
        }
        guard let release = try? await fetcher.fetchRelease(tag: nil, timeout: noticeTimeout) else {
            return nil
        }
        let latest = SelfUpgrade.normalizedVersion(release.tagName)
        saveState(State(lastCheck: now, latestSeen: latest), to: statePath)
        guard SelfUpgrade.Semver.isNewer(latest, than: currentVersion) else { return nil }
        return formatNotice(latestVersion: latest, currentVersion: currentVersion, layout: layout)
    }
}
