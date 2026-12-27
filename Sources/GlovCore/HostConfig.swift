import Foundation

/// The owner's harness config on the Mac, copied into an isolated VM (`HarnessProfile.hostConfig`): one way, as plain
/// files. Symbolic links are followed, so a skill linked from elsewhere arrives as a real directory; a broken link or a
/// cycle is left out and named. Credentials are never copied: a profile may not name such a path, and a file with
/// such a name inside a copied directory is left out.
public enum HostConfig {
    /// Names that hold sign-ins or tokens, wherever they are.
    public static let credentialNames: Set<String> = [
        ".credentials.json", "auth.json", "antigravity-oauth-token", "oauth_creds.json", "credentials.json", ".env",
    ]
    /// The most a copy holds, so a stray tree cannot fill the guest: `maxFiles`, and `defaultMaxMiB` unless
    /// `$GLOV_HOST_CONFIG_MAX_MIB` says otherwise.
    public static let maxFiles = 10_000
    public static let defaultMaxMiB = 256
    public static let maxMiBKey = "GLOV_HOST_CONFIG_MAX_MIB"

    public struct BadLimit: Error, CustomStringConvertible {
        public var description: String
    }

    /// The limit in MiB. Throws `BadLimit` for a value that is no whole number from 1 to 1048576.
    public static func maxMiB(environment: [String: String] = ProcessInfo.processInfo.environment) throws -> Int {
        guard let text = environment[maxMiBKey], !text.isEmpty else { return defaultMaxMiB }
        guard text.utf8.allSatisfy({ (48...57).contains($0) }), let n = Int(text), (1...1 << 20).contains(n) else {
            throw BadLimit(description: "\(maxMiBKey)=\(text): give a whole number of MiB from 1 to \(1 << 20)")
        }
        return n
    }

    static func problems(_ copies: [HarnessProfile.HostCopy], files: [HarnessProfile.File]) -> [String] {
        var problems: [String] = []
        for c in copies {
            for path in [c.host, c.guest] {
                let parts = path.split(separator: "/", omittingEmptySubsequences: false)
                if path.isEmpty || path.hasPrefix("/") || parts.contains("..") || parts.contains("") {
                    problems.append("hostConfig \(path): give a relative path inside the home directory")
                }
                if c.except?.contains(where: { $0.isEmpty || $0.contains("/") }) == true { problems.append("hostConfig \(path): except takes names, not paths") }
                if let last = parts.last, credentialNames.contains(String(last)) {
                    problems.append("hostConfig \(path): holds credentials, which are never copied")
                }
            }
            // glov writes these itself (the placeholders, the proxy's model provider); a copy would undo that.
            for f in files where f.path == c.guest || f.path.hasPrefix(c.guest + "/") || c.guest.hasPrefix(f.path + "/") {
                problems.append("hostConfig \(c.guest): overlaps \(f.path), which glov writes")
            }
        }
        return problems
    }

    /// What `stage` did: the copies made (guest path, files, bytes), and what it left out, with why.
    public struct Report: Equatable, Sendable {
        public var copied: [(guest: String, files: Int, bytes: Int)] = []
        public var skipped: [String] = []
        public var files: Int { copied.reduce(0) { $0 + $1.files } }
        public var bytes: Int { copied.reduce(0) { $0 + $1.bytes } }

        public static func == (a: Report, b: Report) -> Bool {
            a.skipped == b.skipped && a.copied.elementsEqual(b.copied) { $0 == $1 }
        }
    }

    public struct TooLarge: Error, CustomStringConvertible {
        public var description: String
    }

    /// `copies` with each one that leaves something out (`except`) replaced by one for every other entry of its directory
    /// under `hostHome`. Names compare without case, as the Mac's file system does.
    static func expand(_ copies: [HarnessProfile.HostCopy], hostHome: String) -> [HarnessProfile.HostCopy] {
        copies.flatMap { c -> [HarnessProfile.HostCopy] in
            guard let except = c.except else { return [c] }
            let dir = ((hostHome + "/" + c.host) as NSString).resolvingSymlinksInPath
            let names = ((try? FileManager.default.contentsOfDirectory(atPath: dir)) ?? []).filter { n in !except.contains { $0.lowercased() == n.lowercased() } }.sorted()
            return names.map { .init(host: c.host + "/" + $0, guest: c.guest + "/" + $0) }
        }
    }

    /// The command that removes the earlier copies of `copies` below `guestHome` in the guest, but not what an `except`
    /// names. A guest directory with an `except` that is a link is refused before anything is removed: it may lead to a
    /// share, whose files are the Mac's own.
    public static func removal(_ copies: [HarnessProfile.HostCopy], guestHome: String) -> [String] {
        let script = """
            while [ $# -ge 2 ]; do
              d=$1; n=$2; shift 2
              if [ "$n" = 0 ]; then rm -rf -- "$d" || exit 1; continue; fi
              if [ -L "$d" ]; then echo "$d is a link in the VM: remove the link, or pass --no-host-config" >&2; exit 1; fi
              keep=
              while [ "$n" -gt 0 ]; do keep="$keep/$1/"; shift; n=$((n - 1)); done
              for f in "$d"/* "$d"/.[!.]* "$d"/..?*; do
                case "$keep" in *"/${f##*/}/"*) continue ;; esac
                rm -rf -- "$f" || exit 1
              done
            done
            """
        return ["sh", "-c", script, "sh"] + (copies.filter { $0.except != nil } + copies.filter { $0.except == nil }).flatMap { [guestHome + "/" + $0.guest, "\($0.except?.count ?? 0)"] + ($0.except ?? []) }
    }

    /// Copies each of `copies` that exists under `hostHome` into `staging/<guest path>`, links followed. What an
    /// `except` names is left out wherever a link leads to it. Throws `TooLarge` past `maxMiB` or `maxFiles` in all.
    public static func stage(_ copies: [HarnessProfile.HostCopy], hostHome: String, into staging: String, maxMiB: Int = defaultMaxMiB) throws -> Report {
        let fm = FileManager.default
        var report = Report()
        var files = 0, bytes = 0
        let excepted = copies.flatMap { c in (c.except ?? []).compactMap { HostPath.realpath("\(hostHome)/\(c.host)/\($0)")?.lowercased() } }
        for c in expand(copies, hostHome: hostHome) {
            let source = hostHome + "/" + c.host
            guard (try? fm.destinationOfSymbolicLink(atPath: source)) != nil || fm.fileExists(atPath: source) else { continue }
            var copiedFiles = 0, copiedBytes = 0
            // `seen` holds the real paths of the directories above, so a link back up is a cycle.
            func copy(_ from: String, _ to: String, shown: String, seen: Set<String>) throws {
                let real = (from as NSString).resolvingSymlinksInPath
                var isDir = ObjCBool(false)
                guard fm.fileExists(atPath: real, isDirectory: &isDir) else { return report.skipped.append("~/\(shown) (broken link)") }
                if let path = HostPath.realpath(from)?.lowercased(), excepted.contains(where: { path == $0 || path.hasPrefix($0 + "/") }) {
                    return report.skipped.append("~/\(shown) (never copied)")
                }
                let name = (shown as NSString).lastPathComponent
                if name.lowercased() == ".git" { return report.skipped.append("~/\(shown) (never copied)") }
                if credentialNames.contains(name.lowercased()) { return report.skipped.append("~/\(shown) (credentials)") }
                if isDir.boolValue {
                    guard !seen.contains(real) else { return report.skipped.append("~/\(shown) (link cycle)") }
                    try fm.createDirectory(atPath: to, withIntermediateDirectories: true)
                    for child in try fm.contentsOfDirectory(atPath: real).sorted() {
                        try copy(real + "/" + child, to + "/" + child, shown: shown + "/" + child, seen: seen.union([real]))
                    }
                    return
                }
                guard let type = try fm.attributesOfItem(atPath: real)[.type] as? FileAttributeType, type == .typeRegular else {
                    return report.skipped.append("~/\(shown) (not a file)")
                }
                let size = (try fm.attributesOfItem(atPath: real)[.size] as? Int) ?? 0
                files += 1
                bytes += size
                guard files <= maxFiles, bytes <= maxMiB << 20 else {
                    throw TooLarge(description: "the host config is over \(maxFiles) files or \(maxMiB) MiB at ~/\(shown); copy less, raise the MiB with \(maxMiBKey), or pass --no-host-config")
                }
                try fm.createDirectory(atPath: (to as NSString).deletingLastPathComponent, withIntermediateDirectories: true)
                try fm.copyItem(atPath: real, toPath: to)
                copiedFiles += 1
                copiedBytes += size
            }
            try copy(source, staging + "/" + c.guest, shown: c.host, seen: [])
            if copiedFiles > 0 { report.copied.append((c.guest, copiedFiles, copiedBytes)) }
        }
        return report
    }
}
