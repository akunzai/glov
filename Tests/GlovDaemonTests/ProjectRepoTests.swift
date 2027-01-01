import Foundation
import GlovCore
@testable import GlovDaemonAPI
import Synchronization
import Testing

/// `ProjectRepo` against a guest repository in a local folder, as the remote `glov-<vm>` (a path instead of the SSH
/// host): what the Mac sends, what comes back and what glov says.
@Suite struct ProjectRepoTests {
    final class Lines: Sendable {
        let lines = Mutex<[String]>([])
        func add(_ line: String) { lines.withLock { $0.append(line) } }
        var text: String { lines.withLock { $0.joined(separator: "\n") } }
    }

    struct Fixture {
        static let isolatedGitOverrides: [String: String] = [
            "GIT_CONFIG_GLOBAL": "/dev/null",
            "GIT_CONFIG_NOSYSTEM": "1",
        ]

        static func isolatedGitEnvironment() -> [String: String] {
            var env = ProcessInfo.processInfo.environment
            for (key, value) in isolatedGitOverrides { env[key] = value }
            return env
        }

        let root: String, mac: String, guest: String
        let log = Lines()
        var repo: ProjectRepo {
            var r = ProjectRepo(dir: mac, vm: "t", home: GlovHome(path: root), log: { [log] in log.add($0) })
            r.gitEnvironment = Self.isolatedGitOverrides
            return r
        }

        /// Runs the guest's scripts here, as the guest would.
        var run: ProjectRepo.GuestRun {
            { argv, _ in
                let p = Process()
                p.executableURL = URL(fileURLWithPath: argv[0])
                p.arguments = Array(argv.dropFirst())
                p.environment = Self.isolatedGitEnvironment()
                p.standardOutput = FileHandle.nullDevice
                p.standardError = FileHandle.nullDevice
                try await runToExit(p)
                return (Int(p.terminationStatus), "")
            }
        }

        init() async throws {
            root = try shortTempDir()
            mac = root + "/mac"
            guest = root + "/guest"
            try FileManager.default.createDirectory(atPath: guest, withIntermediateDirectories: true)
            try await Self.git(["init", "-q", "-b", "main", mac])
            try await commit(mac, "a.txt", "one\n")
            try await Self.git(["-C", mac, "remote", "add", "glov-t", guest])
            // The owner, as land makes them the committer; signing only where a test turns it on.
            for (key, value) in [("user.name", "Owner"), ("user.email", "owner@example.com"), ("commit.gpgsign", "false")] {
                try await Self.git(["-C", mac, "config", key, value])
            }
            let set = try await run(["/bin/sh", "-c", ProjectGit.guestRepoScript, "sh", guest, "main", "Owner", "owner@example.com", ""], "user")
            #expect(set.code == 0)
        }

        func commit(_ dir: String, _ file: String, _ text: String) async throws {
            try Data(text.utf8).write(to: URL(fileURLWithPath: dir + "/" + file))
            try await Self.git(["-C", dir, "add", file])
            try await Self.git(["-C", dir, "-c", "user.name=t", "-c", "user.email=t@t.invalid", "-c", "commit.gpgsign=false", "commit", "-q", "-m", file])
        }

        @discardableResult
        static func git(_ arguments: [String]) async throws -> String {
            let p = Process()
            p.executableURL = URL(fileURLWithPath: "/usr/bin/env")
            p.arguments = ["git"] + arguments
            p.environment = isolatedGitEnvironment()
            let out = Pipe()
            p.standardOutput = out
            p.standardError = FileHandle.nullDevice
            try await runToExit(p)
            let data = await Blocking.run { out.fileHandleForReading.readDataToEndOfFile() }
            guard p.terminationStatus == 0 else { throw CocoaError(.executableLoad) }
            return String(decoding: data, as: UTF8.self).trimmingCharacters(in: .whitespacesAndNewlines)
        }
    }

    @Test func theBranchGoesToTheGuestAndItsCommitsComeBack() async throws {
        let f = try await Fixture()
        defer { try? FileManager.default.removeItem(atPath: f.root) }
        #expect(await f.repo.push(guest: f.guest, run: f.run) == "main")
        #expect(f.log.text.contains("pushed main to the guest"))
        #expect(try String(contentsOfFile: f.guest + "/a.txt", encoding: .utf8) == "one\n")

        try await f.commit(f.guest, "b.txt", "two\n")
        #expect(await f.repo.fetch(branch: "main"))
        #expect(f.log.text.contains("glov-t/main is 1 commit ahead of main; review with git log main..glov-t/main"))
        #expect(try await Fixture.git(["-C", f.mac, "log", "-1", "--format=%s", "glov-t/main"]) == "b.txt")
        // Nothing of the guest's lands on the Mac's own branch.
        #expect(!FileManager.default.fileExists(atPath: f.mac + "/b.txt"))
    }

    @Test func aBranchTheGuestDeletedStaysWhateverTheOwnerPrunes() async throws {
        let f = try await Fixture()
        defer { try? FileManager.default.removeItem(atPath: f.root) }
        try await Fixture.git(["-C", f.mac, "config", "fetch.prune", "true"])
        #expect(await f.repo.push(guest: f.guest, run: f.run) == "main")
        try await Fixture.git(["-C", f.guest, "branch", "feature"])
        #expect(await f.repo.fetch(branch: nil))
        try await Fixture.git(["-C", f.guest, "branch", "-D", "feature"])
        #expect(await f.repo.fetch(branch: nil))
        #expect(try await !Fixture.git(["-C", f.mac, "for-each-ref", "refs/remotes/glov-t/feature"]).isEmpty)
    }

    @Test func aBranchReplacedByOnesBelowItIsKeptAside() async throws {
        let f = try await Fixture()
        defer { try? FileManager.default.removeItem(atPath: f.root) }
        #expect(await f.repo.push(guest: f.guest, run: f.run) == "main")
        try await Fixture.git(["-C", f.guest, "branch", "feature"])
        #expect(await f.repo.fetch(branch: nil))
        try await Fixture.git(["-C", f.guest, "branch", "-D", "feature"])
        try await Fixture.git(["-C", f.guest, "branch", "feature/x"])
        #expect(await f.repo.fetch(branch: nil), "\(f.log.text)")
        let refs = try await Fixture.git(["-C", f.mac, "for-each-ref", "--format=%(refname)", "refs/remotes/glov-t/"])
        #expect(refs.contains("refs/remotes/glov-t/feature/x") && refs.contains("refs/remotes/glov-t/feature-glov-replaced-"))
    }

    @Test func aFetchEndsWithAGuestThatDoesNotAnswer() async throws {
        let f = try await Fixture()
        defer { try? FileManager.default.removeItem(atPath: f.root) }
        try await Fixture.git(["-C", f.mac, "config", "protocol.ext.allow", "always"])
        try await Fixture.git(["-C", f.mac, "remote", "set-url", "glov-t", "ext::sleep 30"])
        var repo = f.repo
        repo.fetchLimit = .milliseconds(300)
        let started = ContinuousClock.now
        #expect(await !repo.fetch(branch: nil))
        #expect(ContinuousClock.now - started < .seconds(15))
    }

    @Test func aTagNamedAsTheBranchChangesNothing() async throws {
        let f = try await Fixture()
        defer { try? FileManager.default.removeItem(atPath: f.root) }
        try await Fixture.git(["-C", f.mac, "tag", "main"])
        try await f.commit(f.mac, "m.txt", "m\n")
        #expect(await f.repo.push(guest: f.guest, run: f.run) == "main")
        #expect(f.log.text.contains("pushed main to the guest"))
        try await f.commit(f.guest, "b.txt", "two\n")
        _ = await f.repo.fetch(branch: "main")
        #expect(f.log.text.contains("glov-t/main is 1 commit ahead of main"))
        try await f.repo.land(branch: "main") { _, _ in true }
        #expect(f.log.text.contains("has 1 commit for main"))
        try await f.repo.land(branch: nil) { _, _ in true }
        #expect(f.log.text.contains("has nothing main lacks"))
    }

    /// A submodule's commit that is on none of its remotes fails a push that checks.
    @Test func thePushToTheGuestLeavesSubmodulesAlone() async throws {
        let f = try await Fixture()
        defer { try? FileManager.default.removeItem(atPath: f.root) }
        let sub = f.root + "/sub"
        try await Fixture.git(["init", "-q", "-b", "main", sub])
        try await f.commit(sub, "s.txt", "s\n")
        try await Fixture.git(["-C", f.mac, "-c", "protocol.file.allow=always", "submodule", "--quiet", "add", sub, "sub"])
        try await f.commit(f.mac + "/sub", "t.txt", "t\n")
        try await Fixture.git(["-C", f.mac, "add", "sub"])
        try await f.commit(f.mac, "b.txt", "two\n")
        try await Fixture.git(["-C", f.mac, "config", "push.recurseSubmodules", "check"])
        _ = await f.repo.push(guest: f.guest, run: f.run)
        #expect(f.log.text.contains("pushed main to the guest"))
    }

    /// A pre-push hook of the Mac's is for its forges: git-lfs's would try to upload to the guest and fail the push.
    @Test func thePushToTheGuestRunsNoPrePushHook() async throws {
        let f = try await Fixture()
        defer { try? FileManager.default.removeItem(atPath: f.root) }
        let hook = f.mac + "/.git/hooks/pre-push"
        try Data("#!/bin/sh\nexit 1\n".utf8).write(to: URL(fileURLWithPath: hook))
        try FileManager.default.setAttributes([.posixPermissions: 0o755], ofItemAtPath: hook)
        #expect(await f.repo.push(guest: f.guest, run: f.run) == "main")
        #expect(f.log.text.contains("pushed main to the guest"))
    }

    @Test func aGuestAheadOrDivergedKeepsItsOwnAndNothingIsForced() async throws {
        let f = try await Fixture()
        defer { try? FileManager.default.removeItem(atPath: f.root) }
        _ = await f.repo.push(guest: f.guest, run: f.run)
        try await f.commit(f.guest, "b.txt", "two\n")
        let ahead = try await Fixture.git(["-C", f.guest, "rev-parse", "HEAD"])
        f.log.lines.withLock { $0 = [] }
        #expect(await f.repo.push(guest: f.guest, run: f.run) == "main")
        #expect(!f.log.text.contains("pushed"))

        try await f.commit(f.mac, "c.txt", "three\n")
        f.log.lines.withLock { $0 = [] }
        #expect(await f.repo.push(guest: f.guest, run: f.run) == "main")
        #expect(f.log.text.contains("main and glov-t/main have diverged; the guest keeps its own"))
        #expect(try await Fixture.git(["-C", f.guest, "rev-parse", "HEAD"]) == ahead)
    }

    @Test func uncommittedChangesStayAndADetachedHeadSendsNothing() async throws {
        let f = try await Fixture()
        defer { try? FileManager.default.removeItem(atPath: f.root) }
        try Data("dirty\n".utf8).write(to: URL(fileURLWithPath: f.mac + "/a.txt"))
        _ = await f.repo.push(guest: f.guest, run: f.run)
        #expect(f.log.text.contains("warning: 1 change not committed stays on this Mac; the guest gets only commits"))
        #expect(try String(contentsOfFile: f.guest + "/a.txt", encoding: .utf8) == "one\n")

        try await Fixture.git(["-C", f.mac, "checkout", "-q", "--detach"])
        f.log.lines.withLock { $0 = [] }
        #expect(await f.repo.push(guest: f.guest, run: f.run) == nil)
        #expect(f.log.text.contains("HEAD is detached on this Mac; nothing pushed to the guest"))
    }

    // MARK: glov vm land

    /// Pushes the Mac's branch to the guest and makes `files` commits there, by the agent.
    func guestCommits(_ f: Fixture, _ files: [String]) async throws {
        _ = await f.repo.push(guest: f.guest, run: f.run)
        for file in files { try await f.commit(f.guest, file, file + "\n") }
    }

    func landRefs(_ f: Fixture) async throws -> String {
        try await Fixture.git(["-C", f.mac, "for-each-ref", "--format=%(refname)", "refs/glov-land/"])
    }

    @Test func landMakesTheGuestsCommitsTheOwnersSignedAndGivesTheBranchBack() async throws {
        let f = try await Fixture()
        defer { try? FileManager.default.removeItem(atPath: f.root) }
        try await guestCommits(f, ["b.txt", "c.txt"])
        // An SSH signing key of the owner's, which the guest never sees.
        let key = f.root + "/signing"
        let keygen = Process()
        keygen.executableURL = URL(fileURLWithPath: "/usr/bin/ssh-keygen")
        keygen.arguments = ["-q", "-t", "ed25519", "-N", "", "-f", key]
        try await runToExit(keygen)
        for (k, v) in [("gpg.format", "ssh"), ("user.signingkey", key), ("commit.gpgsign", "true")] {
            try await Fixture.git(["-C", f.mac, "config", k, v])
        }
        var asked: String?, about: String?
        let tip = try await Fixture.git(["-C", f.guest, "rev-parse", "HEAD"])
        try await f.repo.land(branch: nil) { asked = $0; about = $1; return true }
        #expect(asked == "make them again on main as your commits? [y/N] ")
        #expect(about == tip)
        #expect(f.log.text.contains("glov-t/main has 2 commits for main:"))
        #expect(f.log.text.components(separatedBy: "(t)\n   1 file changed").count == 3, "each commit with its changes: \(f.log.text)")
        #expect(f.log.text.contains("review them first: git log -p main..\(tip)"))
        #expect(f.log.text.contains("main is yours now, here and in t"))
        let landed = try await Fixture.git(["-C", f.mac, "log", "-2", "--format=%s|%an|%cn", "main"])
        #expect(landed == "c.txt|t|Owner\nb.txt|t|Owner")
        let raw = try await Fixture.git(["-C", f.mac, "cat-file", "commit", "main"])
        #expect(raw.contains("gpgsig -----BEGIN SSH SIGNATURE-----"))
        // The guest has the signed commits in its branch and working tree.
        #expect(try await Fixture.git(["-C", f.guest, "rev-parse", "HEAD"]) == (try await Fixture.git(["-C", f.mac, "rev-parse", "main"])))
        #expect(try String(contentsOfFile: f.guest + "/c.txt", encoding: .utf8) == "c.txt\n")
        #expect(try await landRefs(f).isEmpty)
        // Again: nothing left.
        f.log.lines.withLock { $0 = [] }
        try await f.repo.land(branch: nil) { _, _ in Issue.record("asked again"); return false }
        #expect(f.log.text.contains("glov-t/main has nothing main lacks"))
    }

    @Test func aDeclinedLandChangesNothingAndAnotherBranchMustBeCheckedOut() async throws {
        let f = try await Fixture()
        defer { try? FileManager.default.removeItem(atPath: f.root) }
        try await guestCommits(f, ["b.txt"])
        let before = try await Fixture.git(["-C", f.mac, "rev-parse", "main"])
        await #expect(throws: ProjectRepo.Failure.self) { try await f.repo.land(branch: nil) { _, _ in false } }
        #expect(try await Fixture.git(["-C", f.mac, "rev-parse", "main"]) == before)
        #expect(try await landRefs(f).isEmpty)
        do { try await f.repo.land(branch: "other") { _, _ in true } } catch {
            #expect("\(error)".hasPrefix("check other out in \(f.mac) first"))
        }
        // Changes not committed on the Mac stop it before anything moves.
        try Data("dirty\n".utf8).write(to: URL(fileURLWithPath: f.mac + "/a.txt"))
        do { try await f.repo.land(branch: nil) { _, _ in true }; Issue.record("landed") } catch {
            #expect("\(error)".contains("has changes not committed"))
        }
    }

    @Test func aConflictStopsForTheOwnerAndTheNextLandOnlyGivesTheBranchBack() async throws {
        let f = try await Fixture()
        defer { try? FileManager.default.removeItem(atPath: f.root) }
        _ = await f.repo.push(guest: f.guest, run: f.run)
        try await f.commit(f.guest, "a.txt", "guest\n")
        try await f.commit(f.mac, "a.txt", "mac\n")
        do { try await f.repo.land(branch: nil) { _, _ in true }; Issue.record("landed") } catch {
            #expect("\(error)".contains("the cherry-pick stopped: fix that in \(f.mac)"))
        }
        do { try await f.repo.land(branch: nil) { _, _ in true }; Issue.record("landed") } catch {
            #expect("\(error)".hasPrefix("a cherry-pick is under way"))
        }
        try Data("both\n".utf8).write(to: URL(fileURLWithPath: f.mac + "/a.txt"))
        try await Fixture.git(["-C", f.mac, "add", "a.txt"])
        try await Fixture.git(["-C", f.mac, "-c", "core.editor=true", "cherry-pick", "--continue"])
        f.log.lines.withLock { $0 = [] }
        try await f.repo.land(branch: nil) { _, _ in Issue.record("asked again"); return false }
        #expect(f.log.text.contains("main is yours now"))
        #expect(try String(contentsOfFile: f.guest + "/a.txt", encoding: .utf8) == "both\n")
        #expect(try await landRefs(f).isEmpty)
    }

    /// A land of three guest commits, the second of which stopped at a conflict.
    func conflicted() async throws -> Fixture {
        let f = try await Fixture()
        _ = await f.repo.push(guest: f.guest, run: f.run)
        try await f.commit(f.guest, "b.txt", "b\n")
        try await f.commit(f.guest, "a.txt", "guest\n")
        try await f.commit(f.guest, "c.txt", "c\n")
        try await f.commit(f.mac, "a.txt", "mac\n")
        await #expect(throws: ProjectRepo.Failure.self) { try await f.repo.land(branch: nil) { _, _ in true } }
        return f
    }

    /// Work of the owner's own on the branch does not finish an aborted land.
    @Test func anAbortedLandAsksAgainAfterACommitOfTheOwners() async throws {
        let f = try await conflicted()
        defer { try? FileManager.default.removeItem(atPath: f.root) }
        try await Fixture.git(["-C", f.mac, "cherry-pick", "--abort"])
        try Data("own\n".utf8).write(to: URL(fileURLWithPath: f.mac + "/own.txt"))
        try await Fixture.git(["-C", f.mac, "add", "own.txt"])
        try await Fixture.git(["-C", f.mac, "-c", "user.name=Me", "-c", "user.email=me@example.com", "commit", "-q", "-m", "own"])
        let before = try await Fixture.git(["-C", f.guest, "rev-parse", "main"])
        var asked: [String] = []
        await #expect(throws: ProjectRepo.Failure.self) { try await f.repo.land(branch: nil) { q, _ in asked.append(q); return false } }
        #expect(asked.count == 2 && asked[0].contains("without them") && asked[1].contains("make them again on main"), "\(asked)")
        #expect(try await Fixture.git(["-C", f.guest, "rev-parse", "main"]) == before)
        #expect(try await landRefs(f).isEmpty)
    }

    @Test func aSkippedCommitIsNamedBeforeTheGuestLosesIt() async throws {
        let f = try await conflicted()
        defer { try? FileManager.default.removeItem(atPath: f.root) }
        try await Fixture.git(["-C", f.mac, "cherry-pick", "--skip"])
        let before = try await Fixture.git(["-C", f.guest, "rev-parse", "main"])
        var asked = "", about: String? = "-"
        let refused = await #expect(throws: ProjectRepo.Failure.self) { try await f.repo.land(branch: nil) { q, c in (asked, about) = (q, c); return false } }
        #expect(asked.contains("without it") && about == nil && f.log.text.contains("left out 1 commit of glov-t/main"))
        #expect(refused.map { "\($0)" }?.contains("to land it too: git cherry-pick ") == true)
        #expect(try await Fixture.git(["-C", f.guest, "rev-parse", "main"]) == before)
        try await f.repo.land(branch: nil) { _, _ in true }
        #expect(try await Fixture.git(["-C", f.guest, "log", "--format=%s", "-2"]).split(separator: "\n") == ["c.txt", "b.txt"])
        #expect(try String(contentsOfFile: f.guest + "/a.txt", encoding: .utf8) == "mac\n")
        #expect(try await landRefs(f).isEmpty)
    }

    /// The only commit, skipped or made again as the owner's own: the owner can say that the guest is to have the branch
    /// as it is.
    @Test(arguments: [false, true]) func aLandWhoseCommitsAreNotRecognisedCanEnd(own: Bool) async throws {
        let f = try await Fixture()
        defer { try? FileManager.default.removeItem(atPath: f.root) }
        _ = await f.repo.push(guest: f.guest, run: f.run)
        try await f.commit(f.guest, "a.txt", "guest\n")
        try await f.commit(f.mac, "a.txt", "mac\n")
        await #expect(throws: ProjectRepo.Failure.self) { try await f.repo.land(branch: nil) { _, _ in true } }
        if own {
            try Data("both\n".utf8).write(to: URL(fileURLWithPath: f.mac + "/a.txt"))
            try await Fixture.git(["-C", f.mac, "-c", "user.name=Me", "-c", "user.email=me@example.com", "commit", "-q", "-a", "--reset-author", "-m", "mine"])
        } else { try await Fixture.git(["-C", f.mac, "cherry-pick", "--skip"]) }
        try await f.repo.land(branch: nil) { q, _ in q.contains("without it") }
        #expect(try await Fixture.git(["-C", f.guest, "rev-parse", "main"]) == Fixture.git(["-C", f.mac, "rev-parse", "main"]))
        #expect(try await landRefs(f).isEmpty)
    }

    @Test func aGuestThatCommittedMeanwhileKeepsItsBranchAndTheNextLandTakesOnlyTheNewCommit() async throws {
        let f = try await Fixture()
        defer { try? FileManager.default.removeItem(atPath: f.root) }
        try await guestCommits(f, ["b.txt"])
        // The guest commits while the owner reviews.
        do {
            try await f.repo.land(branch: nil) { _, _ in
                let p = Process()
                p.executableURL = URL(fileURLWithPath: "/bin/sh")
                p.arguments = ["-c", "cd \"$1\" && echo c > c.txt && git add c.txt && git -c user.name=t -c user.email=t@t.invalid -c commit.gpgsign=false commit -q -m c.txt", "sh", f.guest]
                p.environment = Fixture.isolatedGitEnvironment()
                try await runToExit(p)
                return true
            }
            Issue.record("the guest took the branch back")
        } catch {
            #expect("\(error)".hasPrefix("main is landed here, but the guest did not take it back"))
        }
        #expect(try await landRefs(f) == "refs/glov-land/t/main.landed\nrefs/glov-land/t/main.landed.tip")
        f.log.lines.withLock { $0 = [] }
        try await f.repo.land(branch: nil) { _, _ in true }
        #expect(f.log.text.contains("glov-t/main has 1 commit for main:"))
        #expect(try await Fixture.git(["-C", f.mac, "log", "--format=%s", "main"]) == "c.txt\nb.txt\na.txt")
        #expect(try await landRefs(f).isEmpty)
    }

    @Test func mergeCommitsFromTheGuestAreLandedByHand() async throws {
        let f = try await Fixture()
        defer { try? FileManager.default.removeItem(atPath: f.root) }
        _ = await f.repo.push(guest: f.guest, run: f.run)
        try await Fixture.git(["-C", f.guest, "checkout", "-q", "-b", "side"])
        try await f.commit(f.guest, "b.txt", "b\n")
        try await Fixture.git(["-C", f.guest, "checkout", "-q", "main"])
        try await f.commit(f.guest, "c.txt", "c\n")
        try await Fixture.git(["-C", f.guest, "-c", "user.name=t", "-c", "user.email=t@t.invalid", "merge", "-q", "--no-edit", "side"])
        do { try await f.repo.land(branch: nil) { _, _ in true }; Issue.record("landed") } catch {
            #expect("\(error)".hasPrefix("glov-t/main has merge commits that main lacks: land them by hand"))
        }
    }

    @Test func theGuestsTextIsShownPlain() async throws {
        let f = try await Fixture()
        defer { try? FileManager.default.removeItem(atPath: f.root) }
        _ = await f.repo.push(guest: f.guest, run: f.run)
        try Data("c\n".utf8).write(to: URL(fileURLWithPath: f.guest + "/c.txt"))
        try await Fixture.git(["-C", f.guest, "add", "c.txt"])
        try await Fixture.git(["-C", f.guest, "-c", "user.name=a\u{1b}[2Jgent", "-c", "user.email=a@t.invalid", "-c", "commit.gpgsign=false",
            "commit", "-q", "-m", "ok\u{1b}[1A\u{202e}\rdone"])
        try await f.repo.land(branch: nil) { _, _ in true }
        #expect(f.log.text.contains("ok[1Adone (a[2Jgent)"))
        #expect(!f.log.text.unicodeScalars.contains { "\u{1b}\r\u{202e}".unicodeScalars.contains($0) }, "\(f.log.text.debugDescription)")
        #expect("\(ProjectRepo.Failure("a\u{1b}[2J\tb\nc"))" == "a[2J\tb\nc")
    }

    @Test func aReviewLandsOnlyTheCommitReviewed() async throws {
        let f = try await Fixture()
        defer { try? FileManager.default.removeItem(atPath: f.root) }
        try await guestCommits(f, ["b.txt"])
        let reviewed = try await Fixture.git(["-C", f.guest, "rev-parse", "HEAD"])
        let before = try await Fixture.git(["-C", f.mac, "rev-parse", "main"])
        try await f.commit(f.guest, "c.txt", "c\n")
        let now = try await Fixture.git(["-C", f.guest, "rev-parse", "HEAD"])
        // The branch moved on since the review, and a short hash or a name is not the commit.
        for stale in [reviewed, String(now.prefix(12)), "main"] {
            do {
                try await f.repo.land(branch: nil) { try ProjectRepo.reviewed(stale, commit: try #require($1)); return true }
                Issue.record("landed \(stale)")
            } catch {
                #expect("\(error)".contains("the guest's branch is at \(now), not at the commit you reviewed"))
                #expect("\(error)".contains("git log -p \(stale)..\(now)), then run again with --yes=\(now)"))
            }
        }
        #expect(try await Fixture.git(["-C", f.mac, "rev-parse", "main"]) == before)
        #expect(try await landRefs(f).isEmpty)
        try await f.repo.land(branch: nil) { try ProjectRepo.reviewed(now, commit: try #require($1)); return true }
        #expect(try await Fixture.git(["-C", f.mac, "log", "--format=%s", "main"]) == "c.txt\nb.txt\na.txt")
    }

    /// The owner undid a land that the guest had not taken back.
    @Test func aLandAfterAResetAsksForTheCommitsAgain() async throws {
        let f = try await Fixture()
        defer { try? FileManager.default.removeItem(atPath: f.root) }
        try await guestCommits(f, ["b.txt", "c.txt"])
        try Data("dirty\n".utf8).write(to: URL(fileURLWithPath: f.guest + "/a.txt"))
        await #expect(throws: ProjectRepo.Failure.self) { try await f.repo.land(branch: nil) { _, _ in true } }
        try await Fixture.git(["-C", f.mac, "reset", "-q", "--hard", "HEAD~2"])
        try await Fixture.git(["-C", f.guest, "checkout", "-q", "a.txt"])
        let before = try await Fixture.git(["-C", f.guest, "rev-parse", "main"])
        var asked = false
        await #expect(throws: ProjectRepo.Failure.self) { try await f.repo.land(branch: nil) { _, _ in asked = true; return false } }
        #expect(asked)
        #expect(try await Fixture.git(["-C", f.guest, "rev-parse", "main"]) == before)
        try await f.repo.land(branch: nil) { _, _ in true }
        #expect(FileManager.default.fileExists(atPath: f.mac + "/c.txt"))
        #expect(try await landRefs(f).isEmpty)
    }

    @Test(arguments: [false, true]) func aCommitRevertedAndMadeAgainLandsWhole(refused: Bool) async throws {
        let f = try await Fixture()
        defer { try? FileManager.default.removeItem(atPath: f.root) }
        try await guestCommits(f, ["b.txt"])
        if refused {
            try Data("dirty\n".utf8).write(to: URL(fileURLWithPath: f.guest + "/a.txt"))
            await #expect(throws: ProjectRepo.Failure.self) { try await f.repo.land(branch: nil) { _, _ in true } }
            try await Fixture.git(["-C", f.guest, "checkout", "-q", "a.txt"])
        } else {
            _ = await f.repo.fetch(branch: nil)
            try await f.commit(f.mac, "own.txt", "own\n")
            try await Fixture.git(["-C", f.mac, "cherry-pick", "glov-t/main"])
        }
        for _ in 0..<2 { try await Fixture.git(["-C", f.guest, "revert", "--no-edit", "HEAD"]) }
        try await f.repo.land(branch: nil) { _, _ in true }
        for dir in [f.mac, f.guest] { #expect(FileManager.default.fileExists(atPath: dir + "/b.txt")) }
    }

    @Test func anEmptyCommitLands() async throws {
        let f = try await Fixture()
        defer { try? FileManager.default.removeItem(atPath: f.root) }
        try await guestCommits(f, [])
        try await Fixture.git(["-C", f.guest, "commit", "-q", "--allow-empty", "-m", "trigger CI"])
        try await f.commit(f.guest, "b.txt", "b\n")
        try await f.repo.land(branch: nil) { _, _ in true }
        #expect(try await Fixture.git(["-C", f.mac, "log", "--format=%s", "main"]) == "b.txt\ntrigger CI\na.txt")
    }

    /// Push options and signed pushes, which the guest's git does not take, from a shallow clone.
    @Test func theOwnersPushSettingsAndAShallowCloneKeepNothingFromTheGuest() async throws {
        let f = try await Fixture()
        defer { try? FileManager.default.removeItem(atPath: f.root) }
        try await f.commit(f.mac, "b.txt", "b\n")
        let source = f.root + "/source"
        try FileManager.default.moveItem(atPath: f.mac, toPath: source)
        try await Fixture.git(["clone", "-q", "--depth", "1", "file://" + source, f.mac])
        for (key, value) in [("remote.glov-t.url", f.guest), ("remote.glov-t.fetch", "+refs/heads/*:refs/remotes/glov-t/*"), ("push.pushOption", "ci.skip"), ("push.gpgSign", "true")] {
            try await Fixture.git(["-C", f.mac, "config", key, value])
        }
        _ = await f.repo.push(guest: f.guest, run: f.run)
        #expect(f.log.text.contains("pushed main to the guest"), "\(f.log.text)")
    }

    @Test func aSHA256ProjectReachesTheGuest() async throws {
        let f = try await Fixture()
        defer { try? FileManager.default.removeItem(atPath: f.root) }
        for dir in [f.mac, f.guest] { try FileManager.default.removeItem(atPath: dir) }
        try FileManager.default.createDirectory(atPath: f.guest, withIntermediateDirectories: true)
        try await Fixture.git(["init", "-q", "-b", "main", "--object-format=sha256", f.mac])
        try await f.commit(f.mac, "a.txt", "one\n")
        try await Fixture.git(["-C", f.mac, "remote", "add", "glov-t", f.guest])
        #expect(try await f.run(["/bin/sh", "-c", ProjectGit.guestRepoScript, "sh", f.guest, "main", "Owner", "owner@example.com", "", "sha256"], "user").code == 0)
        _ = await f.repo.push(guest: f.guest, run: f.run)
        #expect(f.log.text.contains("pushed main to the guest"), "\(f.log.text)")
    }

    @Test func landBringsTheGuestsLFSFiles() async throws {
        guard (try? await Fixture.git(["lfs", "version"])) != nil else { return }
        let f = try await Fixture()
        defer { try? FileManager.default.removeItem(atPath: f.root) }
        try await guestCommits(f, [])
        for dir in [f.mac, f.guest] { try await Fixture.git(["-C", dir, "lfs", "install", "--local"]) }
        try await f.commit(f.guest, ".gitattributes", "*.bin filter=lfs diff=lfs merge=lfs -text\n")
        let content = String(repeating: "content", count: 1000)
        try await f.commit(f.guest, "x.bin", "first\n")
        try await f.commit(f.guest, "x.bin", content)
        try await f.repo.land(branch: nil) { _, _ in true }
        #expect(f.log.text.contains("with 2 LFS files (1 MiB)"), "\(f.log.text)")
        #expect(try String(contentsOfFile: f.mac + "/x.bin", encoding: .utf8) == content)
        #expect(try await Fixture.git(["-C", f.mac, "status", "--porcelain"]).isEmpty)
    }

    /// The owner undid and redid what the guest then undid.
    @Test func aGuestsChangeIsNotTakenForAnotherOfTheOwners() async throws {
        let f = try await Fixture()
        defer { try? FileManager.default.removeItem(atPath: f.root) }
        try await guestCommits(f, ["q.txt"])
        try Data("dirty\n".utf8).write(to: URL(fileURLWithPath: f.guest + "/a.txt"))
        await #expect(throws: ProjectRepo.Failure.self) { try await f.repo.land(branch: nil) { _, _ in true } }
        try await Fixture.git(["-C", f.guest, "checkout", "-q", "a.txt"])
        for dir in [f.mac, f.mac, f.guest] { try await Fixture.git(["-C", dir, "revert", "--no-edit", "HEAD"]) }
        var asked = ""
        try await f.repo.land(branch: nil) { q, _ in asked = q; return true }
        #expect(asked.contains("make them again"))
        for dir in [f.mac, f.guest] { #expect(!FileManager.default.fileExists(atPath: dir + "/q.txt")) }
    }

    @Test func theGuestsCommitsAreReplacedOnlyAfterAsking() async throws {
        let f = try await Fixture()
        defer { try? FileManager.default.removeItem(atPath: f.root) }
        try await guestCommits(f, ["b.txt"])
        _ = await f.repo.fetch(branch: nil)
        try await f.commit(f.mac, "own.txt", "own\n")
        try await Fixture.git(["-C", f.mac, "cherry-pick", "glov-t/main"])
        let before = try await Fixture.git(["-C", f.guest, "rev-parse", "main"])
        var asked = ""
        await #expect(throws: ProjectRepo.Failure.self) { try await f.repo.land(branch: nil) { q, _ in asked = q; return false } }
        #expect(asked.contains("give the guest your main in place of it?"))
        #expect(try await Fixture.git(["-C", f.guest, "rev-parse", "main"]) == before)
        try await f.commit(f.guest, "c.txt", "c\n")
        try await f.repo.land(branch: nil) { _, _ in true }
        #expect(f.log.text.contains("without 1 commit, whose changes main has already"))
    }

    /// The first was landed, with its revert.
    @Test func aCommitMadeAgainAfterItsRevertWasLandedIsNotLost() async throws {
        let f = try await Fixture()
        defer { try? FileManager.default.removeItem(atPath: f.root) }
        try await guestCommits(f, ["b.txt"])
        try await Fixture.git(["-C", f.guest, "revert", "--no-edit", "HEAD"])
        try Data("dirty\n".utf8).write(to: URL(fileURLWithPath: f.guest + "/a.txt"))
        await #expect(throws: ProjectRepo.Failure.self) { try await f.repo.land(branch: nil) { _, _ in true } }
        try await Fixture.git(["-C", f.guest, "checkout", "-q", "a.txt"])
        try await Fixture.git(["-C", f.guest, "revert", "--no-edit", "HEAD"])
        _ = await f.repo.fetch(branch: nil)
        #expect(try await f.repo.unlanded().count == 1)
        try await f.repo.land(branch: nil) { _, _ in true }
        for dir in [f.mac, f.guest] { #expect(FileManager.default.fileExists(atPath: dir + "/b.txt")) }
    }

    @Test func aLandThatAnUntrackedFileStoppedCanGoOnAndARenamedBranchIsNamed() async throws {
        let f = try await Fixture()
        defer { try? FileManager.default.removeItem(atPath: f.root) }
        try await guestCommits(f, ["b.txt", "c.txt", "d.txt"])
        try Data("mine\n".utf8).write(to: URL(fileURLWithPath: f.mac + "/c.txt"))
        await #expect(throws: ProjectRepo.Failure.self) { try await f.repo.land(branch: nil) { _, _ in true } }
        try FileManager.default.removeItem(atPath: f.mac + "/c.txt")
        try await f.repo.land(branch: nil) { _, _ in true }
        #expect(try await Fixture.git(["-C", f.mac, "log", "--format=%s", "main"]) == "d.txt\nc.txt\nb.txt\na.txt")
        try await Fixture.git(["-C", f.guest, "branch", "-m", "feature"])
        let refused = await #expect(throws: ProjectRepo.Failure.self) { try await f.repo.land(branch: nil) { _, _ in true } }
        #expect(refused?.description.contains("no longer has a branch main") == true)
    }

    // MARK: glov vm delete

    /// What delete would lose: per fetched guest branch, its commits no local branch has by content, so a landed commit
    /// (another hash, same change) does not count.
    @Test func deleteListsTheGuestsCommitsNoLocalBranchHas() async throws {
        let f = try await Fixture()
        defer { try? FileManager.default.removeItem(atPath: f.root) }
        #expect(try await f.repo.unlanded().isEmpty)  // nothing fetched yet
        try await guestCommits(f, ["b.txt", "c.txt"])
        try await Fixture.git(["-C", f.guest, "checkout", "-q", "-b", "side"])
        try await f.commit(f.guest, "d.txt", "d\n")
        _ = await f.repo.fetch(branch: nil)
        #expect(try await f.repo.unlanded() == ["glov-t/main: 2 commits main lacks", "glov-t/side: 3 commits HEAD lacks"])
        try await Fixture.git(["-C", f.guest, "checkout", "-q", "main"])
        try await f.repo.land(branch: nil) { _, _ in true }
        #expect(try await f.repo.unlanded() == ["glov-t/side: 1 commit HEAD lacks"])
    }

    /// git writes a remote branch's short name longer once a local branch has it.
    @Test func deleteListsTheCommitsOfABranchWhoseNameALocalBranchHasToo() async throws {
        let f = try await Fixture()
        defer { try? FileManager.default.removeItem(atPath: f.root) }
        try await guestCommits(f, ["b.txt"])
        _ = await f.repo.fetch(branch: nil)
        try await Fixture.git(["-C", f.mac, "branch", "-q", "--no-track", "glov-t/main", "main"])
        #expect(try await f.repo.unlanded() == ["glov-t/main: 1 commit main lacks"])
    }

    @Test func anSSHConfigThatIsNotUTF8IsLeftAlone() async throws {
        let f = try await Fixture()
        defer { try? FileManager.default.removeItem(atPath: f.root) }
        let file = f.root + "/home/.ssh/config"
        try f.repo.include(in: file, home: f.root + "/home")
        #expect(try String(contentsOfFile: file, encoding: .utf8).contains("Include "))
        let old = Data("# caf\u{e9}\nHost a\n".unicodeScalars.map { UInt8($0.value) })
        try old.write(to: URL(fileURLWithPath: file))
        #expect(throws: (any Error).self) { try f.repo.include(in: file, home: f.root + "/home") }
        #expect(try Data(contentsOf: URL(fileURLWithPath: file)) == old)
        try old.write(to: URL(fileURLWithPath: f.repo.sshConfigPath))
        #expect(throws: (any Error).self) { try f.repo.editSSHConfig { $0 + "x" } }
        #expect(try Data(contentsOf: URL(fileURLWithPath: f.repo.sshConfigPath)) == old)
    }

    @Test func commitsThatCannotBeComparedAreNotCalledLanded() async throws {
        let f = try await Fixture()
        defer { try? FileManager.default.removeItem(atPath: f.root) }
        try await guestCommits(f, ["b.txt"])
        _ = await f.repo.fetch(branch: nil)
        try await Fixture.git(["-C", f.mac, "checkout", "-q", "--orphan", "empty"])
        try await Fixture.git(["-C", f.mac, "branch", "-q", "-D", "main"])
        let lines = try await f.repo.unlanded()
        #expect(lines.count == 1 && lines[0].contains("glov-t/main: could not be compared"), "\(lines)")
        try FileManager.default.removeItem(atPath: f.mac)
        await #expect(throws: (any Error).self) { try await f.repo.unlanded() }
    }

    @Test func forgettingTheVMRemovesItsRemoteLandStateAndSSHHost() async throws {
        let f = try await Fixture()
        defer { try? FileManager.default.removeItem(atPath: f.root) }
        try await guestCommits(f, ["b.txt"])
        _ = await f.repo.fetch(branch: nil)
        try await Fixture.git(["-C", f.mac, "update-ref", "refs/glov-land/t/main.landed", "HEAD"])
        let host = { (vm: String) in ProjectGit.SSHHost(vm: vm, key: "/k", knownHosts: "/h", relay: "relay \(vm)") }
        try Data(ProjectGit.withSSHHost(ProjectGit.withSSHHost("", host("t")), host("u")).utf8)
            .write(to: URL(fileURLWithPath: f.repo.sshConfigPath))
        await f.repo.forget()
        #expect(try await Fixture.git(["-C", f.mac, "remote"]).isEmpty)
        #expect(try await Fixture.git(["-C", f.mac, "for-each-ref", "refs/remotes/", "refs/glov-land/"]).isEmpty)
        let left = try String(contentsOfFile: f.repo.sshConfigPath, encoding: .utf8)
        #expect(!ProjectGit.hasSSHHost(left, vm: "t") && ProjectGit.hasSSHHost(left, vm: "u"))
    }

    // MARK: a guest tree in use, and runs at once

    /// A push would move the tree under a harness at work (updateInstead): the guest keeps it, and glov says why.
    @Test func noPushWhileAProgramWorksInTheGuestsTree() async throws {
        let f = try await Fixture()
        defer { try? FileManager.default.removeItem(atPath: f.root) }
        _ = await f.repo.push(guest: f.guest, run: f.run)
        try await f.commit(f.mac, "b.txt", "b\n")
        let before = try await Fixture.git(["-C", f.guest, "rev-parse", "HEAD"])
        let base = f.run
        let busy: ProjectRepo.GuestRun = { argv, user in
            argv.contains(ProjectGit.guestBusyScript) ? (0, "claude\n") : try await base(argv, user)
        }
        #expect(await f.repo.push(guest: f.guest, run: busy) == "main")
        #expect(try await Fixture.git(["-C", f.guest, "rev-parse", "HEAD"]) == before)
        #expect(f.log.text.contains("not pushed: claude runs in \(f.guest) in the guest, whose tree stays as it is; end it"))
        // Once it is done, the next run pushes.
        #expect(await f.repo.push(guest: f.guest, run: f.run) == "main")
        #expect(try await Fixture.git(["-C", f.guest, "rev-parse", "HEAD"]) == (try await Fixture.git(["-C", f.mac, "rev-parse", "main"])))
    }

    /// Runs for many VMs at once each keep their block: the edits take turns under ssh_config.lock.
    @Test func concurrentSSHConfigEditsKeepEveryVMsBlock() async throws {
        let f = try await Fixture()
        defer { try? FileManager.default.removeItem(atPath: f.root) }
        let names = (0..<24).map { "vm\($0)" }
        let home = f.repo.home, mac = f.mac
        await withTaskGroup(of: Void.self) { group in
            for name in names {
                group.addTask {
                    await Blocking.run {
                        let repo = ProjectRepo(dir: mac, vm: name, home: home, log: { _ in })
                        try? repo.editSSHConfig {
                            Thread.sleep(forTimeInterval: 0.002)  // widen the window a lost update needs
                            return ProjectGit.withSSHHost($0, .init(vm: name, key: "/k", knownHosts: "/h", relay: "relay"))
                        }
                    }
                }
            }
        }
        let text = try String(contentsOfFile: f.repo.sshConfigPath, encoding: .utf8)
        #expect(names.filter { !ProjectGit.hasSSHHost(text, vm: $0) }.isEmpty)
    }
}

