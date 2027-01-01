import Foundation
import GlovCore

/// The Mac's repository of a git-mode project (`ProjectGit`): git run in it, reaching VM `vm`'s guest repository over SSH
/// through glov's ssh_config. Nothing of the guest's runs here: fetch runs no hooks of the guest's and copies no config.
public struct ProjectRepo: Sendable {
    public let dir: String
    public let vm: String
    public let home: GlovHome
    /// Where warnings and progress go (stderr).
    let log: @Sendable (String) -> Void
    /// Extra environment variables merged into `git` invocations (used by tests to isolate global git config).
    var gitEnvironment: [String: String] = [:]
    /// How long a guest may take over a fetch, which `glov vm stop` waits for.
    var fetchLimit: Duration = .seconds(300)

    public init(dir: String, vm: String, home: GlovHome, log: @escaping @Sendable (String) -> Void = { FileHandle.standardError.write(Data(($0 + "\n").utf8)) }) {
        self.dir = dir
        self.vm = vm
        self.home = home
        self.log = log
    }

    public struct Failure: Error, CustomStringConvertible {
        public let description: String
        init(_ description: String) { self.description = plain(description) }
    }

    /// Runs a command in the guest as `as` ("system" or "user"); its exit code and output tail.
    public typealias GuestRun = (_ argv: [String], _ as: String) async throws -> (code: Int, tail: String)

    public var remote: String { ProjectGit.remote(vm: vm) }
    public var sshConfigPath: String { home.path + "/ssh_config" }

    /// git in the project, its output trimmed; throws with git's stderr when it fails. It waits through a termination
    /// handler and reads the pipes off the cooperative pool (`Blocking`).
    @discardableResult
    public func git(_ arguments: [String]) async throws -> String { try await git(arguments, limit: nil) }

    /// `git`, ended after `limit`.
    private func git(_ arguments: [String], limit: Duration?) async throws -> String {
        let p = Process()
        p.executableURL = URL(fileURLWithPath: try Self.gitPath())
        p.arguments = ["-C", dir] + arguments
        var env = ProcessInfo.processInfo.environment
        for (key, value) in gitEnvironment { env[key] = value }
        // glov's ssh_config, so git reaches glov-<vm> whether or not ~/.ssh/config includes it.
        env["GIT_SSH_COMMAND"] = "ssh -F " + ProjectAgent.shellQuote(sshConfigPath) + " -o ConnectTimeout=20 -o ServerAliveInterval=15"
        env["GIT_TERMINAL_PROMPT"] = "0"
        p.environment = env
        let out = Pipe(), err = Pipe()
        p.standardOutput = out
        p.standardError = err
        p.standardInput = FileHandle.nullDevice
        let (exited, exit) = AsyncStream<Void>.makeStream()
        p.terminationHandler = { _ in exit.yield(); exit.finish() }
        try p.run()
        // Both pipes at once: one left unread can fill and stall git.
        // A task of its own: git's ssh may hold them open after git was ended.
        let (ended, end) = AsyncStream<(Data, Data)?>.makeStream()
        Task {
            async let output = Blocking.run { out.fileHandleForReading.readDataToEndOfFile() }
            async let errorOutput = Blocking.run { err.fileHandleForReading.readDataToEndOfFile() }
            let both = await (output, errorOutput)
            for await _ in exited {}
            end.yield(both)
        }
        let watchdog = limit.map { limit in
            Task {
                try await Task.sleep(for: limit)
                end.yield(nil)
            }
        }
        defer { watchdog?.cancel() }
        var result: (Data, Data)?
        for await both in ended { result = both; break }
        guard let (data, errors) = result else {
            p.terminate()
            throw Failure("git \(Self.command(arguments)) failed: the guest did not finish within \(limit ?? .zero)")
        }
        guard p.terminationStatus == 0 else {
            let detail = String(decoding: errors, as: UTF8.self).trimmingCharacters(in: .whitespacesAndNewlines)
            throw Failure("git \(Self.command(arguments)) failed" + (detail.isEmpty ? "" : ": \(detail)"))
        }
        return String(decoding: data, as: UTF8.self).trimmingCharacters(in: .whitespacesAndNewlines)
    }

    /// The git command that `arguments` run and its first argument, after options of git's own.
    private static func command(_ arguments: [String]) -> String {
        var rest = arguments[...]
        while rest.first == "-c" { rest = rest.dropFirst(2) }
        return rest.prefix(2).joined(separator: " ")
    }

    /// Whether git succeeds.
    public func gitSucceeds(_ arguments: [String]) async -> Bool { (try? await git(arguments)) != nil }

    /// The checked-out branch; nil for a detached HEAD.
    public func currentBranch() async -> String? {
        // Whole: git writes the short one longer when a tag has it too.
        let prefix = "refs/heads/"
        return (try? await git(["symbolic-ref", "-q", "HEAD"])).flatMap { $0.hasPrefix(prefix) ? String($0.dropFirst(prefix.count)) : nil }
    }

    /// Fetches from the guest. The guest's branches land only under refs/remotes/glov-<vm>/*; git runs no hook of the
    /// guest's, and glov keeps it from following the guest's `.gitmodules` into submodule fetches.
    private func fetchGuest() async throws {
        let fetch = { _ = try await git(["-c", "fetch.recurseSubmodules=false", "fetch", "-q", "--no-prune", remote], limit: fetchLimit) }
        let started = ContinuousClock.now
        do { try await fetch() } catch {
            // Not after the limit: whoever waits for this waited long enough.
            guard ContinuousClock.now - started < fetchLimit, await moveReplaced() else { throw error }
            try await fetch()
        }
    }

    /// Renames the fetched branches the guest no longer has whose names keep git from fetching others: feature, once it is
    /// feature/x. They stay, as they may hold the only copy of commits that were not landed. Whether there were any.
    private func moveReplaced() async -> Bool {
        let prefix = "refs/remotes/\(remote)/"
        guard let listed = try? await git(["ls-remote", "--heads", remote], limit: fetchLimit),
            let have = try? await git(["for-each-ref", "--format=%(objectname) %(refname)", prefix])
        else { return false }
        let heads = Set(listed.split(separator: "\n").compactMap { $0.split(separator: "\t").last.map { String($0.dropFirst("refs/heads/".count)) } })
        var moved = false
        for line in have.split(separator: "\n") {
            let parts = line.split(separator: " ", maxSplits: 1).map(String.init)
            guard parts.count == 2 else { continue }
            let (id, branch) = (parts[0], String(parts[1].dropFirst(prefix.count)))
            guard !heads.contains(branch), heads.contains(where: { $0.hasPrefix(branch + "/") || branch.hasPrefix($0 + "/") }) else { continue }
            let kept = branch.replacingOccurrences(of: "/", with: "-") + "-glov-replaced-" + id.prefix(7)
            guard await gitSucceeds(["update-ref", prefix + kept, id]), await gitSucceeds(["update-ref", "-d", parts[1], id]) else { continue }
            moved = true
            say("the guest replaced its branch \(branch) with others; what was fetched of it is now \(remote)/\(kept)")
        }
        return moved
    }

    /// Sets up git's way into the VM: its host in glov's ssh_config (and an Include in ~/.ssh/config once the owner
    /// agrees), the guest's repository at `guest`, and the remote `glov-<vm>` here.
    public func connect(config: VMConfig, guest: String, run: GuestRun) async throws {
        try writeSSHHost(config: config)
        offerInclude()
        let made = try await run(["install", "-d", "-o", CloudInitSeed.user, "-g", CloudInitSeed.user, guest], "system")
        guard made.code == 0 else { throw Failure("making \(guest) in the guest exited \(made.code): \(made.tail)") }
        let name = (try? await git(["config", "user.name"])) ?? ""
        let email = (try? await git(["config", "user.email"])) ?? ""
        // A sign-in written into the URL stays here: the guest gets the forge's placeholder through glov secret instead.
        let origin = ProjectGit.withoutCredentials((try? await git(["config", "--get", "remote.origin.url"])) ?? "")
        let format = (try? await git(["rev-parse", "--show-object-format"])) ?? ""
        let set = try await run(
            ["/bin/sh", "-c", ProjectGit.guestRepoScript, "sh", guest, await currentBranch() ?? "main", name, email, origin, format == "sha1" ? "" : format], "user")
        guard set.code == 0 else { throw Failure("setting up the guest's repository exited \(set.code): \(set.tail)") }
        let url = ProjectGit.host(vm: vm) + ":" + guest
        if let current = try? await git(["remote", "get-url", remote]) {
            if current != url { try await git(["remote", "set-url", remote, url]) }
        } else {
            try await git(["remote", "add", remote, url])
            say("added the remote \(remote) (\(url)) to \(dir)")
        }
        // The guest's tags stay out of the project's own.
        try await git(["config", "remote.\(remote).tagOpt", "--no-tags"])
        // A branch the guest deleted may be the only copy of its commits here, whatever the owner's fetch.prune says.
        try await git(["config", "remote.\(remote).prune", "false"])
    }

    /// Sends the current branch to the guest and checks it out there; the branch, nil for a detached HEAD. It fetches
    /// first and pushes only what the guest's branch lacks: a guest ahead keeps its commits, and one whose branch went
    /// another way, or with changes not committed, keeps its state and glov says so. It never forces.
    public func push(guest: String, run: GuestRun) async -> String? {
        guard let branch = await currentBranch() else {
            say("warning: HEAD is detached on this Mac; nothing pushed to the guest")
            return nil
        }
        // A push moves the guest's working tree (updateInstead), and a checkout switches it: not under a harness at work.
        if let busy = try? await run(["/bin/sh", "-c", ProjectGit.guestBusyScript, "sh", guest], "user"), busy.code == 0 {
            let program = busy.tail.trimmingCharacters(in: .whitespacesAndNewlines)
            say("not pushed: \(program.isEmpty ? "a program" : program) runs in \(guest) in the guest, whose tree stays as it is; "
                + "end it (exit the harness, or detach and close what runs there), then run again to push \(branch)")
            return branch
        }
        if let status = try? await git(["status", "--porcelain"]), !status.isEmpty {
            let n = status.split(separator: "\n").count
            say("warning: \(n) change\(n == 1 ? "" : "s") not committed stay\(n == 1 ? "s" : "") on this Mac; the guest gets only commits")
        }
        do { try await fetchGuest() } catch { say("warning: fetching from the guest failed: \(error)") }
        let ref = "refs/heads/" + branch, theirs = "refs/remotes/\(remote)/\(branch)"
        if await gitSucceeds(["rev-parse", "--verify", "-q", theirs]) {
            if await gitSucceeds(["merge-base", "--is-ancestor", ref, theirs]) {
                // The guest has all of it, and maybe more: nothing to send.
                return await checkout(guest: guest, branch: branch, run: run)
            }
            if await !gitSucceeds(["merge-base", "--is-ancestor", theirs, ref]) {
                say("warning: \(branch) and \(remote)/\(branch) have diverged; the guest keeps its own (git log \(branch)...\(remote)/\(branch))")
                return await checkout(guest: guest, branch: branch, run: run)
            }
        }
        // --no-verify: this Mac's pre-push hooks are for its forges (git-lfs's would try to upload to the guest). Nor its
        // submodules, whatever the owner's git config says: they have no such remote.
        // Nor signed or with push options: the guest's git takes neither.
        do { try await git(["-c", "push.pushOption=", "push", "-q", "--no-verify", "--no-signed", "--no-recurse-submodules", remote, ref + ":" + ref]) } catch {
            say("warning: \(branch) was not pushed to the guest, which keeps its own state: \(error)")
            return branch
        }
        say("pushed \(branch) to the guest")
        return await checkout(guest: guest, branch: branch, run: run)
    }

    /// Puts the guest's repository on `branch`, unless changes not committed there keep it where it is.
    private func checkout(guest: String, branch: String, run: GuestRun) async -> String {
        let r = try? await run(["/bin/sh", "-c", ProjectGit.guestBranchScript, "sh", guest, branch], "user")
        if r?.code != 0 { say("warning: the guest stays on its own branch, not \(branch): \(r?.tail ?? "")") }
        return branch
    }

    /// Brings the guest's branches back as `refs/remotes/glov-<vm>/*` and says how far the guest's `branch` is ahead.
    @discardableResult
    public func fetch(branch: String?) async -> Bool {
        do { try await fetchGuest() } catch {
            say("warning: fetching from the guest failed: \(error)")
            return false
        }
        if let branch, let n = try? await git(["rev-list", "--count", "refs/heads/\(branch)..refs/remotes/\(remote)/\(branch)"]), n != "0" {
            say("\(remote)/\(branch) is \(n) commit\(n == "1" ? "" : "s") ahead of \(branch); review with git log \(branch)..\(remote)/\(branch)")
        }
        return true
    }

    /// While `glov vm land` is under way, the guest's commit it lands: fetches leave it alone, and the push back expects
    /// the guest's branch there still.
    func landRef(_ branch: String) -> String { "refs/glov-land/\(vm)/\(branch)" }
    /// The local branch as it was before the land: once the owner finished a stopped cherry-pick the branch is past it,
    /// and if they aborted it, it is there.
    func landBase(_ branch: String) -> String { landRef(branch) + ".base" }
    /// The guest's commit last landed whose push back the guest refused, having committed since: the next land takes
    /// only what follows it, since a commit whose conflict the owner resolved differs from the guest's.
    func landedRef(_ branch: String) -> String { landRef(branch) + ".landed" }
    /// The local branch then: one that lost it since, as after a git reset, may lack what was landed.
    func landedTip(_ branch: String) -> String { landedRef(branch) + ".tip" }

    /// `glov vm land`: the guest's new commits on `requested` (the checked-out branch by default) made again on the local
    /// branch once the owner agrees (`confirm` gets the question and the guest's commit it is about), so they are the
    /// owner's commits, signed as the owner's git config signs; then the branch goes back to the guest, which may push
    /// it and open a pull request with the signatures intact. `commit` is nil when the question is whether the guest may
    /// lose commits, which having reviewed them does not answer.
    public func land(branch requested: String?, confirm: (_ question: String, _ commit: String?) async throws -> Bool) async throws {
        let current = await currentBranch()
        guard let branch = requested ?? current, branch == current else {
            throw Failure("check \(requested ?? "a branch") out in \(dir) first: glov vm land makes the guest's commits again on the checked-out branch")
        }
        if await pickInProgress() {
            throw Failure("a cherry-pick is under way in \(dir): resolve it and git cherry-pick --continue (or --abort), then glov vm land \(vm) again")
        }
        // Whole, as git takes a tag of the same name first.
        let ours = "refs/heads/\(branch)", theirs = "refs/remotes/\(remote)/\(branch)", pending = landRef(branch)

        // A land that stopped at a conflict, now finished: only the push back is left. The guest loses a commit that
        // was not landed only if the owner says so; with none landed (an abort, or commits made again in another way), the
        // land starts anew otherwise.
        if let sha = try? await git(["rev-parse", "--verify", "-q", pending]) {
            let base = (try? await git(["rev-parse", "--verify", "-q", landBase(branch)])) ?? ""
            let tip = (try? await git(["rev-parse", "HEAD"])) ?? ""
            if !base.isEmpty, await gitSucceeds(["merge-base", "--is-ancestor", base, tip]) {
                let (some, missing) = try await landed(since: base, sha, limit: await landLimit(branch, sha))
                if missing.isEmpty { return try await pushBack(branch, sha) }
                let them = missing.count == 1 ? "it" : "them"
                say("the land that stopped left out \(missing.count) commit\(missing.count == 1 ? "" : "s") of \(remote)/\(branch):\n\(await describe(missing))")
                var refusal = "not landed"
                do {
                    if try await confirm("give the guest your \(branch) without \(them)? [y/N] ", nil) { return try await pushBack(branch, sha) }
                } catch let error where !(error is Failure) { refusal = "\(error)" }
                if some {
                    throw Failure("\(refusal); to land \(them) too: git cherry-pick \(missing.joined(separator: " ")), then glov vm land \(vm)")
                }
            }
            await dropLandRefs(branch)
        }

        guard await fetch(branch: nil) else { throw Failure("fetching from \(vm) failed") }
        guard let sha = try? await git(["rev-parse", "--verify", "-q", theirs]) else { throw Failure("the guest has no branch \(branch)") }
        if let heads = try? await git(["ls-remote", remote, ours], limit: fetchLimit), heads.isEmpty {
            throw Failure("the guest no longer has a branch \(branch); what was last fetched of it is \(remote)/\(branch)")
        }
        let limit = await landLimit(branch, sha)
        let merges = (try? await git(["rev-list", "--merges", sha, "^" + ours, "^" + (limit.isEmpty ? ours : limit)])) ?? ""
        guard merges.isEmpty else {
            throw Failure("\(remote)/\(branch) has merge commits that \(branch) lacks: land them by hand (git log \(branch)..\(theirs))")
        }
        // By content: a commit landed before under another hash is not one of them.
        var picks = ProjectGit.cherryPicks(try await cherry(ours, sha, limit: limit))
        if let first = picks.first {
            // All from the first on: a later one whose content is there already may make again what one before it reverts.
            picks = [first] + (try await git(["rev-list", "--reverse", "--topo-order", first + ".." + sha, "^" + ours])).split(separator: "\n").map(String.init)
        } else {
            if await gitSucceeds(["merge-base", "--is-ancestor", sha, ours]) {
                say("\(remote)/\(branch) has nothing \(branch) lacks")
                return
            }
            // Landed before, under other hashes: give the guest the local ones. The owner may have taken the same change for
            // another reason, so without asking only right after a land.
            let replaced = sha == limit ? [] : await commits(ours, sha, limit: limit)
            if !replaced.isEmpty {
                say("\(branch) has the changes of \(replaced.count) commit\(replaced.count == 1 ? "" : "s") of \(remote)/\(branch) already:\n\(await describe(replaced))")
                guard try await confirm("give the guest your \(branch) in place of \(replaced.count == 1 ? "it" : "them")? [y/N] ", sha) else { throw Failure("not landed") }
            }
            return try await pushBack(branch, sha)
        }
        if let status = try? await git(["status", "--porcelain", "--untracked-files=no"]), !status.isEmpty {
            throw Failure("\(dir) has changes not committed: commit or stash them first")
        }
        say("\(remote)/\(branch) has \(picks.count) commit\(picks.count == 1 ? "" : "s") for \(branch):\n\(await describe(picks))")
        let left = await commits(ours, sha, limit: limit).filter { !picks.contains($0) }
        if !left.isEmpty {
            say("without \(left.count) commit\(left.count == 1 ? "" : "s"), whose changes \(branch) has already:\n\(await describe(left))")
        }
        let files = await lfsFiles(ours: ours, theirs: sha)
        if !files.isEmpty {
            say("with \(files.count) LFS file\(files.count == 1 ? "" : "s") (\(LFSFile.mib(files.reduce(0) { $0 + $1.size }))), copied from the guest before the commits are made")
        }
        say("review them first: git log -p \(branch)..\(sha)")
        guard try await confirm("make them again on \(branch) as your commits? [y/N] ", sha) else { throw Failure("not landed") }
        try await copyLFS(files)
        let tip = try await git(["rev-parse", "HEAD"])
        try await git(["update-ref", landBase(branch), tip])
        try await git(["update-ref", pending, sha])
        // cherry-pick keeps each author, makes the owner the committer and signs as commit.gpgsign says; one already
        // applied is dropped, one that was empty from the start is not.
        do { try await git(["cherry-pick", "--allow-empty", "--empty=drop"] + picks) } catch {
            if await pickStopped() {
                throw Failure("\(error)\nthe cherry-pick stopped: fix that in \(dir) and git cherry-pick --continue (or --abort), then glov vm land \(vm) again to give the guest the branch")
            }
            // It could not start a commit, over an untracked file, say: git would refuse the next one.
            _ = try? await git(["cherry-pick", "--quit"])
            await dropLandRefs(branch)
            throw error
        }
        try await pushBack(branch, sha)
    }

    /// A commit's full hash, SHA-1 or SHA-256, in lower case: a shorter one, or a ref, may come to name another commit.
    public static func isFullCommit(_ s: String) -> Bool { (s.count == 40 || s.count == 64) && s.allSatisfy { "0123456789abcdef".contains($0) } }

    /// Refuses to land the guest's branch at `commit` unless that is the commit the owner reviewed.
    public static func reviewed(_ reviewed: String, commit: String) throws {
        guard reviewed == commit else {
            throw Failure("not landed: the guest's branch is at \(commit), not at the commit you reviewed; see what differs (git log -p \(reviewed)..\(commit)), then run again with --yes=\(commit)")
        }
    }

    /// The commit of the guest's branch at `sha` up to which it was landed before (`landedRef`), or "".
    private func landLimit(_ branch: String, _ sha: String) async -> String {
        guard let limit = try? await git(["rev-parse", "--verify", "-q", landedRef(branch)]),
              await gitSucceeds(["merge-base", "--is-ancestor", limit, sha]),
              await gitSucceeds(["merge-base", "--is-ancestor", landedTip(branch), "refs/heads/" + branch])
        else { return "" }  // or a branch, the guest's or this one, went another way since
        return limit
    }

    /// Compares the guest's commits up to `sha` with those made since `base`: whether any was landed, and the ones that
    /// were not. A commit is landed when its content is there, or, as resolving a conflict changes that, one with its
    /// author and author date, which cherry-pick keeps.
    private func landed(since base: String, _ sha: String, limit: String) async throws -> (some: Bool, missing: [String]) {
        let format = "--format=%an%x09%ae%x09%at%x00%s"
        var made = try await git(["log", format, base + "..HEAD"]).split(separator: "\n").map(String.init)
        var commits: [(sha: String, key: String, there: Bool, done: Bool)] = []  // there: by content
        for line in try await cherry("HEAD", sha, limit: limit).split(separator: "\n") {
            let parts = line.split(separator: " ").map(String.init)
            guard parts.count == 2 else { continue }
            commits.append((parts[1], try await git(["log", "-1", format, parts[1]]), parts[0] == "-", false))
        }
        var some = false
        // The surest matches first, so that a commit does not count for another of the same second: with the subject,
        // then by author and second alone.
        for subject in [true, false] {
            let key = { (s: String) in subject ? s : String(s.prefix { $0 != "\0" }) }
            for there in [true, false] {
                for i in commits.indices where !commits[i].done && commits[i].there == there {
                    guard let match = made.firstIndex(where: { key($0) == key(commits[i].key) }) else { continue }
                    made.remove(at: match)
                    (commits[i].done, some) = (true, true)
                }
            }
        }
        let missing = commits.filter { !$0.done && !$0.there }.map(\.sha)
        return (some, missing)
    }

    /// A line per commit, with what it changes.
    private func describe(_ commits: [String]) async -> String {
        let log = (try? await git(["log", "--no-walk=unsorted", "--shortstat", "--format=%h %s (%an)"] + commits)) ?? ""
        return log.split(separator: "\n").map { "  " + $0 }.joined(separator: "\n")
    }

    /// `git cherry`, which marks a commit of `theirs` "-" when `branch` has one with its content. Unless both made
    /// each such change as often, none is taken to be there: one was reverted, and maybe made again, on one side only.
    private func cherry(_ branch: String, _ theirs: String, limit: String = "") async throws -> String {
        let out = try await git(["cherry", branch, theirs] + (limit.isEmpty ? [] : [limit]))
        guard out.contains("- ") else { return out }
        var more: [Substring: Int] = [:]  // of theirs than of branch's, by change
        for (side, by) in [("--left-only", -1), ("--right-only", 1)] {
            let ids = try await git(["-c", "alias.glov-patch-ids=" + Self.patchIDs, "glov-patch-ids", side, branch + "..." + theirs])
            for line in ids.split(separator: "\n") { more[line.prefix { $0 != " " }, default: 0] += by }
        }
        return more.values.contains { $0 != 0 } ? out.replacingOccurrences(of: "- ", with: "+ ") : out
    }

    /// Prints a line for each commit of the range `$2` on the side `$1` whose change the other side has too, with an ID of
    /// that change first.
    private static let patchIDs = #"!f() { git rev-list --no-merges --cherry-mark "$1" "$2" | sed -n 's/^=//p' |"#
        + " git diff-tree --stdin -p --no-ext-diff --no-textconv --ignore-submodules=none | git patch-id --stable; }; f"

    /// The commits of `theirs` that `ours` lacks, by hash, oldest first, after `limit` if set.
    private func commits(_ ours: String, _ theirs: String, limit: String) async -> [String] {
        ((try? await git(["rev-list", "--reverse", "--topo-order", theirs, "^" + ours] + (limit.isEmpty ? [] : ["^" + limit]))) ?? "").split(separator: "\n").map(String.init)
    }

    /// A cherry-pick that stopped at a conflict, or whose conflict was committed with commits still to pick.
    func pickInProgress() async -> Bool {
        if let todo = try? await git(["rev-parse", "--path-format=absolute", "--git-path", "sequencer/todo"]),
           FileManager.default.fileExists(atPath: todo) { return true }
        return await pickStopped()
    }

    /// A cherry-pick stopped at a conflict.
    private func pickStopped() async -> Bool { await gitSucceeds(["rev-parse", "--verify", "-q", "CHERRY_PICK_HEAD"]) }

    private func dropLandRefs(_ branch: String) async {
        _ = try? await git(["update-ref", "-d", landRef(branch)])
        _ = try? await git(["update-ref", "-d", landBase(branch)])
    }

    /// Gives the guest the local branch, the landed commits in place of its own, unless its branch moved on since glov
    /// fetched `sha`.
    private func pushBack(_ branch: String, _ sha: String) async throws {
        let ref = "refs/heads/" + branch
        var refused: Error?
        do { try await git(["-c", "push.pushOption=", "push", "-q", "--no-verify", "--no-signed", "--no-recurse-submodules", "--force-with-lease=\(ref):\(sha)", remote, "\(ref):\(ref)"]) } catch { refused = error }
        await dropLandRefs(branch)
        if let refused {
            _ = try? await git(["update-ref", landedRef(branch), sha])
            _ = try? await git(["update-ref", landedTip(branch), ref])
            throw Failure("\(branch) is landed here, but the guest did not take it back (it committed since, or has changes not committed): glov vm land \(vm) again lands what it added\n\(refused)")
        }
        _ = try? await git(["update-ref", "-d", landedRef(branch)])
        _ = try? await git(["update-ref", "-d", landedTip(branch)])
        await fetch(branch: nil)
        say("\(branch) is yours now, here and in \(vm): the agent may push it and open the pull request (new commits there need another glov vm land)")
    }

    /// Per guest branch fetched, how many of its commits no local branch has, by content, against the local branch of the
    /// same name (else HEAD): what `glov vm delete` would lose. Only what was fetched; empty without the remote. A
    /// branch that cannot be compared is listed too.
    public func unlanded() async throws -> [String] {
        // Whole names: git writes the short one longer when a local branch has it too.
        let prefix = "refs/remotes/\(remote)/"
        let refs = try await git(["for-each-ref", "--format=%(refname)", prefix])
        var lines: [String] = []
        for full in refs.split(whereSeparator: \.isWhitespace).map(String.init) where full.hasPrefix(prefix) {
            var base = String(full.dropFirst(prefix.count))
            let ref = "\(remote)/\(base)"
            if base == "HEAD" { continue }  // the remote's HEAD names one of its branches
            if await !gitSucceeds(["rev-parse", "--verify", "-q", "refs/heads/" + base]) { base = "HEAD" }
            guard let cherries = try? await cherry(base == "HEAD" ? base : "refs/heads/" + base, full) else {
                lines.append("\(ref): could not be compared with \(base)")  // HEAD has no commit yet, say
                continue
            }
            let n = ProjectGit.cherryPicks(cherries).count
            if n > 0 { lines.append("\(ref): \(n) commit\(n == 1 ? "" : "s") \(base) lacks") }
        }
        return lines
    }

    /// Removes the VM's remote (its remote-tracking branches with it) and `glov vm land`'s state from the project, and
    /// its host from glov's ssh_config: what `glov vm delete` leaves behind otherwise.
    public func forget() async {
        _ = try? await git(["remote", "remove", remote])
        if let refs = try? await git(["for-each-ref", "--format=%(refname)", "refs/glov-land/\(vm)/"]) {
            for ref in refs.split(whereSeparator: \.isWhitespace) { _ = try? await git(["update-ref", "-d", String(ref)]) }
        }
        try? editSSHConfig { ProjectGit.withoutSSHHost($0, vm: vm) }
    }

    /// Puts VM `vm`'s host in glov's ssh_config.
    public func writeSSHHost(config: VMConfig) throws {
        let glov = Bundle.main.executableURL?.resolvingSymlinksInPath().path ?? CommandLine.arguments[0]
        guard case .relay(var relay, _) = try SSHConnection.route(config: config, glov: glov) else {
            throw Failure("\(vm) is not a VZ VM; git mode reaches the guest through glov ssh-relay")
        }
        if let custom = ProcessInfo.processInfo.environment["GLOV_HOME"] {
            relay = "env GLOV_HOME=" + ProjectAgent.shellQuote(custom).replacingOccurrences(of: "%", with: "%%") + " " + relay
        }
        let host = ProjectGit.SSHHost(
            vm: vm, key: SSHConnection.keyPath(directory: config.directory), knownHosts: SSHConnection.knownHostsPath(directory: config.directory),
            relay: relay)
        try editSSHConfig { ProjectGit.withSSHHost($0, host) }
    }

    /// Rewrites glov's ssh_config with `change`, holding `ssh_config.lock`: glov runs for two projects at once would
    /// otherwise each write back what it read, dropping the other's VM.
    func editSSHConfig(_ change: (String) -> String) throws {
        let lock = open(sshConfigPath + ".lock", O_RDWR | O_CREAT | O_CLOEXEC, 0o600)
        guard lock >= 0 else { throw Failure("opening \(sshConfigPath).lock: \(String(cString: strerror(errno)))") }
        defer { close(lock) }  // closing releases the lock
        while flock(lock, LOCK_EX) != 0 {
            guard errno == EINTR else { throw Failure("locking \(sshConfigPath).lock: \(String(cString: strerror(errno)))") }
        }
        let old = try Self.text(at: sshConfigPath)
        let text = change(old)
        if text != old { try Self.writePrivate(text, to: sshConfigPath) }
    }

    /// Asks once (a no is remembered in ssh_config.declined) to include glov's ssh_config from ~/.ssh/config, so a
    /// manual `git fetch glov-<vm>` works too. glov's own git calls do without it.
    public func offerInclude() {
        let user = NSHomeDirectory()
        let file = user + "/.ssh/config"
        // One glov cannot read is not offered a line: writing it back would lose what is in it.
        guard let text = try? Self.text(at: file) else { return }
        let declined = sshConfigPath + ".declined"
        guard isatty(STDIN_FILENO) == 1, !ProjectGit.hasInclude(text, path: sshConfigPath, home: user),
              !FileManager.default.fileExists(atPath: declined) else { return }
        say("git fetch \(ProjectGit.remote(vm: "<vm>")) works by hand once \(file) has the line\n  \(ProjectGit.includeLine(path: sshConfigPath, home: user))")
        FileHandle.standardError.write(Data("add it at the top? [Y/n] ".utf8))
        guard ["", "y", "yes"].contains((readLine() ?? "n").trimmingCharacters(in: .whitespaces).lowercased()) else {
            try? Self.writePrivate("", to: declined)
            say("not added; glov still pushes and fetches itself")
            return
        }
        do { try include(in: file, home: user) } catch { say("warning: \(file) was not changed: \(error)") }
    }

    /// Puts the Include of glov's ssh_config at the top of `file`, the ssh config of the user with home folder `home`.
    func include(in file: String, home: String) throws {
        let text = try Self.text(at: file)
        let directory = (file as NSString).deletingLastPathComponent
        try FileManager.default.createDirectory(atPath: directory, withIntermediateDirectories: true, attributes: [.posixPermissions: 0o700])
        // Through a link (a dotfile manager's), so the file it points at changes, not the link.
        let target = (try? FileManager.default.destinationOfSymbolicLink(atPath: file)).map { $0.hasPrefix("/") ? $0 : directory + "/" + $0 } ?? file
        try Self.writePrivate(ProjectGit.withInclude(text, path: sshConfigPath, home: home), to: target)
    }

    /// The text of the file at `path`, "" only when there is none: one that cannot be read, or is not UTF-8, throws.
    static func text(at path: String) throws -> String {
        do { return try String(contentsOfFile: path, encoding: .utf8) } catch CocoaError.fileReadNoSuchFile { return "" }
    }

    static func writePrivate(_ text: String, to path: String) throws {
        try Data(text.utf8).write(to: URL(fileURLWithPath: path), options: .atomic)
        try FileManager.default.setAttributes([.posixPermissions: 0o600], ofItemAtPath: path)
    }

    func say(_ line: String) { log(Self.plain(line)) }

    /// `text` without control and format characters but line ends and tabs: it can quote the guest's, such as a commit's
    /// subject or author, which must not drive the terminal.
    static func plain(_ text: String) -> String {
        String(String.UnicodeScalarView(text.unicodeScalars.filter {
            $0 == "\n" || $0 == "\t" || ($0.properties.generalCategory != .control && $0.properties.generalCategory != .format)
        }))
    }

    /// git on PATH.
    static func gitPath() throws -> String {
        for dir in (ProcessInfo.processInfo.environment["PATH"] ?? "").split(separator: ":") where FileManager.default.isExecutableFile(atPath: "\(dir)/git") {
            return "\(dir)/git"
        }
        throw Failure("git is not on PATH")
    }
}
