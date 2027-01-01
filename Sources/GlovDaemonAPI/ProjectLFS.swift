import Foundation
import GlovCore

/// A file's content in Git LFS, which a commit only points to.
struct LFSFile: Equatable {
    /// SHA-256.
    var oid: String
    var size: Int

    var pointer: String { "version https://git-lfs.github.com/spec/v1\noid sha256:\(oid)\nsize \(size)" }

    static func mib(_ n: Int) -> String { "\((n + (1 << 20) - 1) >> 20) MiB" }
}

/// `git fetch` brings a commit's LFS pointers and not what they point to, and no LFS server answers for the guest. The
/// scripts run as git aliases, the same as the Windows edition's (`windows/internal/project/lfs.go`).
extension ProjectRepo {
    /// Prints the small blobs of the commits of `$1` that `$2` lacks.
    private static let pointersScript = #"!f() { git rev-list --objects --no-object-names --filter=blob:limit=1k "$1" "^$2" |"#
        + #" git cat-file --batch-check='%(objecttype) %(objectname)' | sed -n 's/^blob //p' | git cat-file --batch; }; f"#
    /// Runs `$2` in the guest of the remote URL `$1`, and stores up to `$3` bytes of its output as git-lfs does, under
    /// their own hash, whatever the guest sent; it prints the pointer to them.
    private static let copyScript = #"!f() { case "$1" in glov-*:*) eval "$GIT_SSH_COMMAND \"\${1%%:*}\" \"\$2\"" ;; *) sh -c "$2" ;; esac | head -c "$3" | git lfs clean; }; f"#

    /// The LFS files of the commits of `theirs` that `ours` lacks, none when git here does not use LFS: its files stay
    /// pointers then.
    func lfsFiles(ours: String, theirs: String) async -> [LFSFile] {
        guard await gitSucceeds(["config", "--get-regexp", #"^filter\.lfs\.(process|smudge)$"#]) else { return [] }
        let out: String
        do { out = try await git(["-c", "alias.glov-lfs-pointers=" + Self.pointersScript, "glov-lfs-pointers", theirs, ours]) } catch {
            say("warning: cannot look for LFS files: \(error)")
            return []
        }
        let pointer = /[0-9a-f]+ blob [0-9]+\nversion https:\/\/git-lfs\.github\.com\/spec\/v1\noid sha256:([0-9a-f]{64})\nsize ([0-9]{1,15})\n/
        var files: [LFSFile] = []
        for m in (out + "\n").matches(of: pointer) {
            guard let size = Int(m.2), !files.contains(where: { $0.oid == m.1 }) else { continue }
            files.append(.init(oid: String(m.1), size: size))
        }
        return files
    }

    /// Copies `files` from the guest into the LFS store here. One the guest does not have may still come from the
    /// project's own LFS server.
    func copyLFS(_ files: [LFSFile]) async throws {
        guard !files.isEmpty else { return }
        let url = try await git(["config", "--get", "remote.\(remote).url"])
        let host = ProjectGit.host(vm: vm) + ":"
        let path = url.hasPrefix(host) ? String(url.dropFirst(host.count)) : url
        for (i, f) in files.enumerated() {
            say("copying LFS file \(i + 1) of \(files.count) (\(LFSFile.mib(f.size)))")
            let cat = #"cat "$(git -C "# + ProjectAgent.shellQuote(path) + #" rev-parse --path-format=absolute --git-common-dir)/lfs/objects/"#
                + "\(f.oid.prefix(2))/\(f.oid.dropFirst(2).prefix(2))/\(f.oid)\""
            let got = try await git(["-c", "alias.glov-lfs-copy=" + Self.copyScript, "glov-lfs-copy", url, cat, String(f.size + 1)])
            if got != f.pointer { say("warning: the guest does not have the content of LFS file \(f.oid.prefix(12))") }
        }
    }
}
