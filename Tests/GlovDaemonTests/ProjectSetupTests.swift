import Foundation
import GlovCore
import Testing

@testable import GlovDaemon
@testable import GlovDaemonAPI
@testable import glov

private typealias Method = GlovDaemonAPI.Method

/// `ProjectSetup`: what a run of `glov <harness>` does of the setup an earlier one left undone.
@Suite struct ProjectSetupTests {
    struct Interrupted: Error {}

    /// A project VM as its creation leaves it, a project with a GitHub remote, and glovd's dispatcher.
    final class Fixture {
        let root: String
        let home: GlovHome
        let dispatcher: Dispatcher
        var project: String { root + "/app" }
        var asked: [String] = []
        var said: [String] = []
        var calls = 0
        /// Runs before each call of a run: what somebody else does meanwhile.
        var before: ((_ method: String) async throws -> Void)?

        init(pending: [ProjectSetupStep] = ProjectSetupStep.initial(harness: "claude", repository: true), open: Bool = false, sync: VMConfig.Project.Sync = .git) async throws {
            root = try shortTempDir()
            home = GlovHome(path: root + "/home")
            try FileManager.default.createDirectory(atPath: root + "/app/.git", withIntermediateDirectories: true)
            try Data("[remote \"origin\"]\n\turl = https://github.com/o/app.git\n".utf8).write(to: URL(fileURLWithPath: root + "/app/.git/config"))
            try home.create(VMConfig(
                name: "app", directory: home.directory(of: "app"), engine: .vz, firmwareCode: "", tpm: false, isolated: true,
                egress: .init(allow: ["api.anthropic.com"], open: open ? true : nil), harnesses: ["claude"],
                project: .init(path: root + "/app", sync: sync, pending: pending)))
            dispatcher = Dispatcher(home: home, secrets: SecretBroker(home: home, values: MemoryValues()))
            try await call(Method.secretSet, Params.Secret(name: "anthropic", hosts: ["api.anthropic.com"], value: "v"))
            try await call(Method.secretSet, Params.Secret(name: "openai", hosts: ["api.openai.com"], value: "v"))
            try await call(Method.secretSet, Params.Secret(name: "gh", hosts: ["github.com", "api.github.com"], value: "v", forge: "github"))
        }

        deinit { try? FileManager.default.removeItem(atPath: root) }

        @discardableResult func call(_ method: String, _ params: some Encodable) async throws -> JSONValue {
            try await send(method, try JSONValue(encoding: params))
        }

        private func send(_ method: String, _ params: JSONValue) async throws -> JSONValue {
            let response = await dispatcher.handle(.init(id: 1, method: method, params: params))
            if let error = response.error { throw error }
            return response.result ?? .null
        }

        /// One run; `stop` interrupts it at its nth call to glovd, before or after glovd did it.
        func setup(answer: String? = "y", terminal: Bool = true, allowRemotes: Bool = false, stop: (call: Int, after: Bool)? = nil) -> ProjectSetup {
            calls = 0
            asked = []
            said = []
            return ProjectSetup(
                vm: "app", project: project, home: home, terminal: terminal, ask: { self.asked.append($0); return answer },
                allowRemotes: allowRemotes, allowPlainSecrets: false, say: { self.said.append($0) },
                call: { method, params in
                    self.calls += 1
                    try await self.before?(method)
                    if let stop, stop.call == self.calls, !stop.after { throw Interrupted() }
                    let result = try await self.send(method, params)
                    if let stop, stop.call == self.calls { throw Interrupted() }
                    return result
                })
        }

        /// What the setup is for, without the paths of this fixture.
        func outcome() throws -> [[String]?] {
            let c = try home.loadConfig("app")
            return [c.egress?.allow, c.egress?.secrets, c.egress?.repos, c.project?.pending, ProjectRemotes(home: home.path).confirmed(project).sorted()]
        }
        var pending: [String]? { get throws { try home.loadConfig("app").project?.pending } }
    }

    @Test func aRunInterruptedAnywhereIsFinishedByTheNext() async throws {
        let whole = try await Fixture()
        try await whole.setup().finish(resuming: false, wanted: "claude")
        let want = try whole.outcome()
        #expect(want == [["api.anthropic.com", "github.com", "api.github.com"], ["anthropic", "gh"], ["github.com/o/app"], [], ["github.com/o/app"]])
        #expect(whole.calls == 6 && whole.asked.count == 1)
        #expect(!whole.said.contains { $0.hasPrefix("finishing") })
        for call in 1...whole.calls {
            for after in [false, true] {
                let f = try await Fixture()
                await #expect(throws: Interrupted.self) { try await f.setup(stop: (call, after)).finish(resuming: false, wanted: "claude") }
                #expect(try f.pending == (call <= 2 ? ["secrets:claude", "remotes"] : ["remotes"]), "call \(call), after \(after)")
                try await f.setup().finish(resuming: true, wanted: "claude")
                #expect(try f.outcome() == want, "call \(call), after \(after)")
                #expect(f.said.first == "finishing the setup of app: " + (call <= 2 ? "claude's secrets, " : "") + "the repositories of the git remotes")
            }
        }
    }

    @Test func aNoIsKeptAndNobodyIsAskedAgain() async throws {
        let f = try await Fixture()
        try await f.setup(answer: "n").finish(resuming: false, wanted: "claude")
        #expect(try f.outcome() == [["api.anthropic.com"], ["anthropic"], nil, [], []])
        try await f.setup().finish(resuming: true, wanted: "claude")
        #expect(f.asked.isEmpty && f.said.isEmpty && f.calls == 0)
    }

    @Test func anEmptyLineTakesTheDefault() async throws {
        let f = try await Fixture()
        try await f.setup(answer: "").finish(resuming: false, wanted: "claude")
        #expect(try f.outcome() == [["api.anthropic.com"], ["anthropic"], nil, [], []])
    }

    @Test func noAnswerIsAskedAgain() async throws {
        let f = try await Fixture()
        try await f.setup(answer: nil).finish(resuming: false, wanted: "claude")
        #expect(try f.pending == ["remotes"])
        try await f.setup(terminal: false).finish(resuming: true, wanted: "claude")
        #expect(try f.pending == ["remotes"] && f.asked.isEmpty)
        #expect(f.said.last?.contains("--allow-remotes") == true)
        try await f.setup(terminal: false, allowRemotes: true).finish(resuming: true, wanted: "claude")
        #expect(try f.pending == [] && f.home.loadConfig("app").egress?.repos == ["github.com/o/app"])
    }

    /// The guest of a live project may have added a remote since the first run.
    @Test func theFlagCoversNoNewRemoteOfALiveProjectOnALaterRun() async throws {
        let f = try await Fixture(sync: .live)
        try await f.setup(terminal: false).finish(resuming: false, wanted: "claude")
        try await f.setup(terminal: false, allowRemotes: true).finish(resuming: true, wanted: "claude")
        #expect(try f.pending == ["remotes"] && f.home.loadConfig("app").egress?.repos == nil)
        #expect(f.said.last?.contains("in a terminal") == true)
        try await f.setup(answer: "n", allowRemotes: true).finish(resuming: true, wanted: "claude")
        #expect(try f.asked.count == 1 && f.pending == [] && f.home.loadConfig("app").egress?.repos == nil)
    }

    @Test func theFlagCoversTheRemotesOfANewLiveProjectAndConfirmedOnes() async throws {
        let new = try await Fixture(sync: .live)
        try await new.setup(terminal: false, allowRemotes: true).finish(resuming: false, wanted: "claude")
        #expect(try new.home.loadConfig("app").egress?.repos == ["github.com/o/app"])
        let known = try await Fixture(sync: .live)
        try ProjectRemotes(home: known.home.path).confirm(known.project, [try #require(RepoPattern("github.com/o/app"))])
        try await known.setup(terminal: false, allowRemotes: true).finish(resuming: true, wanted: "claude")
        #expect(try known.home.loadConfig("app").egress?.repos == ["github.com/o/app"])
    }

    @Test func aVMWithoutTheRecordIsLeftAsItIs() async throws {
        let f = try await Fixture(pending: [])
        let before = try f.home.loadConfig("app")
        try await f.setup().finish(resuming: true, wanted: "claude")
        #expect(f.asked.isEmpty && f.said.isEmpty && f.calls == 0)
        #expect(try f.home.loadConfig("app") == before)
    }

    @Test func whatTheOwnerTookBackStaysAway() async throws {
        let f = try await Fixture()
        try await f.setup().finish(resuming: false, wanted: "claude")
        try await f.call(Method.secretRevoke, Params.SecretGrant(vm: "app", names: ["anthropic"]))
        try await f.call(Method.secretRepos, Params.SecretRepos(vm: "app", remove: ["github.com/o/app"]))
        try await f.setup().finish(resuming: true, wanted: "claude")
        #expect(try f.home.loadConfig("app").egress?.secrets == ["gh"])
        #expect(try f.home.loadConfig("app").egress?.repos == nil)
    }

    /// The secrets of a second harness: pending from before it is added, and left alone until it is there.
    @Test func aHarnessAddedButNotGrantedItsSecretsGetsThem() async throws {
        let f = try await Fixture(pending: [])
        try f.setup().expect(.secrets(harness: "codex"))
        try await f.setup().finish(resuming: true, wanted: "claude")
        #expect(f.calls == 0)
        #expect(try f.pending == ["secrets:codex"])
        _ = try f.home.update("app") { $0.harnesses = ["claude", "codex"] }
        try await f.setup().finish(resuming: true, wanted: "claude")
        #expect(try f.home.loadConfig("app").egress?.secrets == ["openai"])
        #expect(try f.pending == [])
    }

    @Test func aVMMadeBeforeProjectsWereRecordedKeepsNoRecord() async throws {
        let f = try await Fixture(pending: [])
        _ = try f.home.update("app") { $0.project = nil }
        try f.setup().expect(.secrets(harness: "claude"))
        try await f.setup().complete(.secrets(harness: "claude"))
        #expect(try f.home.loadConfig("app").project == nil)
        #expect(try f.home.loadConfig("app").egress?.secrets == ["anthropic"])
    }

    @Test func plainSecretsDeclinedAreDoneButNotUnanswered() async throws {
        // No built-in profile takes a secret in tmpfs, so glovd is told of one.
        for (answer, terminal, pending) in [("n", true, []), ("", true, []), (nil, true, ["secrets:claude"]), ("y", false, ["secrets:claude"])] as [(String?, Bool, [String]?)] {
            let f = try await Fixture(pending: [.secrets(harness: "claude")], open: true)
            await f.dispatcher.setHarnessProfilesForTesting([try JSONDecoder().decode(HarnessProfile.self, from: Data("""
                {"name": "claude", "title": "T", "command": "t", "verified": {"version": "1", "date": "2026-11-03"}, "docs": [],
                 "secrets": [{"name": "anthropic", "delivery": "tmpfs", "file": ".t/cred.json", "hosts": ["api.anthropic.com"]}],
                 "environment": {}, "files": [], "runtime": [], "install": [], "installScript": "", "userNamespaces": false, "notes": []}
                """.utf8))])
            var error: (any Error)?
            do { try await f.setup(answer: answer, terminal: terminal).finish(resuming: false, wanted: "claude") } catch let e { error = e }
            #expect((error is RPCError) == (pending != []))
            #expect(try f.pending == pending, "\(answer ?? "end of input")")
            #expect(try f.home.loadConfig("app").egress?.secrets == nil)
        }
    }

    @Test func aStepOfANewerGlovIsKept() async throws {
        let f = try await Fixture()
        _ = try f.home.update("app") { $0.project?.pending = ["later", "remotes"] }
        try await f.setup().finish(resuming: true, wanted: "claude")
        #expect(try f.pending == ["later"])
    }

    @Test func aWorktreeWhoseRepositoryCannotBeSharedIsRefused() throws {
        let fm = FileManager.default
        // Project shares must be below /Users or /Volumes, which the temporary directory with the repository is not.
        let outside = try #require(HostPath.realpath(try shortTempDir()))
        let base = fm.homeDirectoryForCurrentUser.path + "/Library/Caches/glov-test-\(UUID().uuidString)"
        defer { for dir in [outside, base] { try? fm.removeItem(atPath: dir) } }
        let home = GlovHome(path: outside + "/home")
        for (main, ok) in [(outside + "/main", false), (base + "/main", true)] {
            let project = base + "/wt", git = main + "/.git", dir = git + "/worktrees/wt"
            for made in [project, dir, git + "/objects", git + "/refs"] { try fm.createDirectory(atPath: made, withIntermediateDirectories: true) }
            try Data("ref: refs/heads/main\n".utf8).write(to: URL(fileURLWithPath: git + "/HEAD"))
            try Data("gitdir: \(dir)\n".utf8).write(to: URL(fileURLWithPath: project + "/.git"))
            try Data("\(project)/.git\n".utf8).write(to: URL(fileURLWithPath: dir + "/gitdir"))
            #expect(try ProjectSetup.shares(project: project, sync: .git, home: home).isEmpty)
            if ok {
                #expect(try ProjectSetup.shares(project: project, sync: .live, home: home).map(\.hostPath) == [project, git])
            } else {
                #expect(throws: ProvisionError.self) { try ProjectSetup.shares(project: project, sync: .live, home: home) }
            }
        }
    }

    /// `glov vm create` with what `glov <harness>` gives it: vm.json has all of it at once.
    @Test(.timeLimit(.minutes(1))) func theVMIsCreatedWithItsProjectAndSteps() async throws {
        var create = try VMCommand.Create.parse(["app", "--engine", "vz", "--isolated", "--harness", "claude", "--egress", "open", "--disk-size", "1G"])
        #expect(create.project == nil && create.projectShares.isEmpty)
        let home = GlovHome(path: try shortTempDir())
        defer { try? FileManager.default.removeItem(atPath: home.path) }
        for file in ["cloud.raw", "guest"] { try Data(count: 4096).write(to: URL(fileURLWithPath: home.path + "/" + file)) }
        try FileManager.default.setAttributes([.posixPermissions: 0o755], ofItemAtPath: home.path + "/guest")
        let project = VMConfig.Project(path: "/Users/me/app", sync: .live, pending: ProjectSetupStep.initial(harness: "claude", repository: true))
        let share = VMConfig.Share(name: ProjectAgent.shareName, hostPath: "/Users/me/app", guestPath: "/Users/me/app")
        create.project = project
        create.projectShares = [share]
        let command = create
        let shares = try command.initialShares(home)
        let config = try await offPool {
            try command.linuxProvisioner(image: home.path + "/cloud.raw", guestService: home.path + "/guest", shares: shares).create(in: home)
        }
        #expect(config.project == project && config.project?.pending == ["secrets:claude", "remotes"])
        #expect(config.shares.map(\.name) == [HarnessSessions.shareName, ProjectAgent.shareName] && config.shares.last == share)
        #expect(config.egress?.open == true && config.harnesses == ["claude"])
    }

    /// What the owner takes back while its step is pending stays away as well: the removal ends the step.
    @Test func takingBackWhatAPendingStepGaveEndsIt() async throws {
        func grant(_ name: String) -> Params.SecretGrant { .init(vm: "app", names: [name]) }
        // The calls of a first run: list, grant; list, repos, grant, allow. A run stopped after one is also what glovd's
        // "saved, but ..." leaves.
        let cases: [(name: String, stop: Int, take: (Fixture) async throws -> Void, pending: [String])] = [
            ("granted, not recorded", 2, { try await $0.call(Method.secretRevoke, grant("anthropic")) }, ["remotes"]),
            ("the secret deleted", 2, { try await $0.call(Method.secretRemove, Params.Secret(name: "anthropic")) }, ["remotes"]),
            ("a repository", 4, { try await $0.call(Method.secretRepos, Params.SecretRepos(vm: "app", remove: ["github.com/o/app"])) }, []),
            ("the git secret", 5, { try await $0.call(Method.secretRevoke, grant("gh")) }, []),
            ("the git secret deleted", 5, { try await $0.call(Method.secretRemove, Params.Secret(name: "gh")) }, []),
            // A host ends nothing: an install takes its own away as well.
            ("the git secret's host", 6, { try await $0.call(Method.egressRemove, Params.Egress(vm: "app", hosts: ["api.github.com"])) }, ["remotes"]),
            ("another host", 6, { try await $0.call(Method.egressRemove, Params.Egress(vm: "app", hosts: ["api.anthropic.com"])) }, ["remotes"]),
        ]
        for c in cases {
            let f = try await Fixture()
            await #expect(throws: Interrupted.self) { try await f.setup(stop: (c.stop, true)).finish(resuming: false, wanted: "claude") }
            try await c.take(f)
            #expect(try f.pending == c.pending, "\(c.name)")
            let before = try f.home.loadConfig("app").egress
            try await f.setup(answer: nil).finish(resuming: true, wanted: "claude")
            #expect(try f.home.loadConfig("app").egress == before, "\(c.name)")
        }
    }

    /// An install allows its hosts and takes them away, the git secret's among them: the owner took nothing back, so the
    /// question is still asked.
    @Test func anInstallsHostsLeaveTheRemotesPending() async throws {
        for harness in ["claude", "codex"] {
            let f = try await Fixture()
            try await f.setup(terminal: false).finish(resuming: false, wanted: "claude")
            let before = try #require(try f.home.loadConfig("app").egress?.allow)
            let hosts = try HarnessProfile.named(harness).install + GuestTools.base.hosts
            let added = Set(hosts).subtracting(before).sorted()
            #expect(added.contains("github.com"), "\(harness)")
            try await f.call(Method.egressAllow, Params.Egress(vm: "app", hosts: added))
            try await f.call(Method.egressRemove, Params.Egress(vm: "app", hosts: added))
            #expect(try f.pending == ["remotes"], "\(harness)")
            try await f.setup().finish(resuming: true, wanted: "claude")
            #expect(try f.asked.count == 1 && f.home.loadConfig("app").egress?.repos == ["github.com/o/app"], "\(harness)")
        }
    }

    /// The first run adds glov's own remote after the question, so a later run finds it in the project's config.
    @Test func glovsOwnRemoteIsNotOffered() async throws {
        let origin = "[remote \"origin\"]\n\turl = https://github.com/o/app.git\n"
        let own = "[remote \"\(ProjectGit.remote(vm: "app"))\"]\n\turl = \(ProjectGit.host(vm: "app")):/Users/me/app\n"
        for (config, repos) in [(origin + own, ["github.com/o/app"]), (own, nil)] as [(String, [String]?)] {
            let f = try await Fixture(pending: [.remotes])
            try Data(config.utf8).write(to: URL(fileURLWithPath: f.project + "/.git/config"))
            try await f.setup().finish(resuming: true, wanted: "claude")
            #expect(try f.asked.count == (repos == nil ? 0 : 1) && f.home.loadConfig("app").egress?.repos == repos)
            #expect(!f.said.contains { $0.contains("glov-app") })
            #expect(try f.pending == [])
        }
    }

    /// The secrets of a harness whose install failed, granted by hand and later revoked.
    @Test func aSecretGrantedByHandAndRevokedIsNotGrantedAgain() async throws {
        let f = try await Fixture(pending: [.secrets(harness: "codex")])
        _ = try f.home.update("app") { $0.harnesses = ["claude", "codex"] }
        try await f.call(Method.secretGrant, Params.SecretGrant(vm: "app", names: ["openai"]))
        #expect(try f.pending == ["secrets:codex"])
        try await f.call(Method.secretRevoke, Params.SecretGrant(vm: "app", names: ["openai"]))
        try await f.setup().finish(resuming: true, wanted: "claude")
        #expect(try f.home.loadConfig("app").egress?.secrets == nil)
        #expect(try f.pending == [])
    }

    /// Two runs at once: a step that ended after a run read the record, or while its question waited, is not done.
    @Test func aStepThatEndedMeanwhileIsNotDone() async throws {
        for step in [ProjectSetupStep.secrets(harness: "claude"), .remotes] {
            let f = try await Fixture()
            f.before = { if $0 == Method.secretList { _ = try f.home.update("app") { $0.project?.finish(step) } } }
            try await f.setup().complete(step)
            #expect(try f.home.loadConfig("app").egress == .init(allow: ["api.anthropic.com"]), "\(step)")
        }
    }

    /// An older glovd drops the record when it writes vm.json: the run goes on as it did.
    @Test func aRecordLostToAnOlderGlovdDoesNotStopTheRun() async throws {
        let f = try await Fixture()
        f.before = { if $0 == Method.secretGrant { _ = try f.home.update("app") { $0.project?.pending = nil } } }
        try await f.setup().finish(resuming: false, wanted: "claude")
        #expect(try f.home.loadConfig("app").egress?.secrets == ["anthropic", "gh"])
    }

    @Test func anotherHarnesssFailingStepDoesNotStopTheRun() async throws {
        let f = try await Fixture(pending: [.secrets(harness: "codex"), .remotes])
        _ = try f.home.update("app") { $0.harnesses = ["claude", "codex"] }
        f.before = { if $0 == Method.secretGrant { throw RPCError(code: RPCError.failed, message: "no value") } }
        try await f.setup(answer: "n").finish(resuming: true, wanted: "claude")
        #expect(try f.pending == ["secrets:codex"])
        #expect(f.asked.count == 1 && f.said.contains { $0.hasPrefix("warning: codex's secrets: no value") })
        await #expect(throws: RPCError.self) { try await f.setup().finish(resuming: true, wanted: "codex") }
        #expect(try f.pending == ["secrets:codex"])
    }

    /// The secrets are pending from before the harness is added, and granted after it.
    @Test func addingAHarnessRecordsItsStepFirst() async throws {
        let f = try await Fixture(pending: [])
        for fails in [true, false] {
            do {
                try await f.setup().add("codex") {
                    #expect(try f.pending == ["secrets:codex"] && f.home.loadConfig("app").egress?.secrets == nil)
                    if fails { throw Interrupted() }
                }
                #expect(!fails)
            } catch is Interrupted { #expect(try fails && f.pending == ["secrets:codex"]) }
        }
        #expect(try f.pending == [] && f.home.loadConfig("app").egress?.secrets == ["openai"])
    }

    @Test func onlyAWholeLineIsAnAnswer() {
        #expect(ProjectSetup.answer("y\n") == "y\n" && ProjectSetup.answer("y\r\n") != nil && ProjectSetup.answer("\n") != nil)
        #expect(ProjectSetup.answer("y") == nil && ProjectSetup.answer("") == nil && ProjectSetup.answer(nil) == nil)
    }

    /// `glov claude` on a project whose VM exists finishes the setup before it starts the VM: here the setup fails.
    @Test(.timeLimit(.minutes(1))) func theCommandFinishesTheSetupBeforeItStartsTheVM() async throws {
        let f = try await Fixture()
        let project = try #require(HostPath.realpath(f.project)), name = ProjectAgent.vmName(project: project)
        try f.home.create(VMConfig(
            name: name, directory: f.home.directory(of: name), engine: .vz, firmwareCode: "", tpm: false, isolated: true, egress: .init(),
            harnesses: ["claude"], project: .init(path: project, sync: .git, pending: [.secrets(harness: "claude")])))
        try Data("broken".utf8).write(to: URL(fileURLWithPath: f.home.path + "/secrets.json"))
        let daemon = try DaemonProcess(home: f.home)
        defer { daemon.process.terminate() }
        try await daemon.waitUntilReady()
        let run = try await runglov(["claude"], home: f.home, directory: project)
        #expect(run.status == 1 && run.err.contains("finishing the setup of \(name): claude's secrets"), "\(run.err)")
        #expect(!run.err.contains("starting"))
        #expect(try f.home.loadConfig(name).project?.pending == ["secrets:claude"])
    }
}
