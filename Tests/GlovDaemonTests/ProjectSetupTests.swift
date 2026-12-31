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

        init(pending: [ProjectSetupStep] = ProjectSetupStep.initial(harness: "claude", repository: true), open: Bool = false) async throws {
            root = try shortTempDir()
            home = GlovHome(path: root + "/home")
            try FileManager.default.createDirectory(atPath: root + "/app/.git", withIntermediateDirectories: true)
            try Data("[remote \"origin\"]\n\turl = https://github.com/o/app.git\n".utf8).write(to: URL(fileURLWithPath: root + "/app/.git/config"))
            try home.create(VMConfig(
                name: "app", directory: home.directory(of: "app"), engine: .vz, firmwareCode: "", tpm: false, isolated: true,
                egress: .init(allow: ["api.anthropic.com"], open: open ? true : nil), harnesses: ["claude"],
                project: .init(path: root + "/app", sync: .git, pending: pending)))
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
        try await whole.setup().finish(resuming: false)
        let want = try whole.outcome()
        #expect(want == [["api.anthropic.com", "github.com", "api.github.com"], ["anthropic", "gh"], ["github.com/o/app"], nil, ["github.com/o/app"]])
        #expect(whole.calls == 6 && whole.asked.count == 1)
        #expect(!whole.said.contains { $0.hasPrefix("finishing") })
        for call in 1...whole.calls {
            for after in [false, true] {
                let f = try await Fixture()
                await #expect(throws: Interrupted.self) { try await f.setup(stop: (call, after)).finish(resuming: false) }
                #expect(try f.pending == (call <= 2 ? ["secrets:claude", "remotes"] : ["remotes"]), "call \(call), after \(after)")
                try await f.setup().finish(resuming: true)
                #expect(try f.outcome() == want, "call \(call), after \(after)")
                #expect(f.said.first == "finishing the setup of app: " + (call <= 2 ? "claude's secrets, " : "") + "the repositories of the git remotes")
            }
        }
    }

    @Test func aNoIsKeptAndNobodyIsAskedAgain() async throws {
        let f = try await Fixture()
        try await f.setup(answer: "n").finish(resuming: false)
        #expect(try f.outcome() == [["api.anthropic.com"], ["anthropic"], nil, nil, []])
        try await f.setup().finish(resuming: true)
        #expect(f.asked.isEmpty && f.said.isEmpty && f.calls == 0)
    }

    @Test func anEmptyLineTakesTheDefault() async throws {
        let f = try await Fixture()
        try await f.setup(answer: "").finish(resuming: false)
        #expect(try f.outcome() == [["api.anthropic.com"], ["anthropic"], nil, nil, []])
    }

    @Test func noAnswerIsAskedAgain() async throws {
        let f = try await Fixture()
        try await f.setup(answer: nil).finish(resuming: false)
        #expect(try f.pending == ["remotes"])
        try await f.setup(terminal: false).finish(resuming: true)
        #expect(try f.pending == ["remotes"] && f.asked.isEmpty)
        #expect(f.said.last?.contains("--allow-remotes") == true)
        try await f.setup(terminal: false, allowRemotes: true).finish(resuming: true)
        #expect(try f.pending == nil && f.home.loadConfig("app").egress?.repos == ["github.com/o/app"])
    }

    @Test func aVMWithoutTheRecordIsLeftAsItIs() async throws {
        let f = try await Fixture(pending: [])
        let before = try f.home.loadConfig("app")
        try await f.setup().finish(resuming: true)
        #expect(f.asked.isEmpty && f.said.isEmpty && f.calls == 0)
        #expect(try f.home.loadConfig("app") == before)
    }

    @Test func whatTheOwnerTookBackStaysAway() async throws {
        let f = try await Fixture()
        try await f.setup().finish(resuming: false)
        try await f.call(Method.secretRevoke, Params.SecretGrant(vm: "app", names: ["anthropic"]))
        try await f.call(Method.secretRepos, Params.SecretRepos(vm: "app", remove: ["github.com/o/app"]))
        try await f.setup().finish(resuming: true)
        #expect(try f.home.loadConfig("app").egress?.secrets == ["gh"])
        #expect(try f.home.loadConfig("app").egress?.repos == nil)
    }

    /// The secrets of a second harness: pending from before it is added, and left alone until it is there.
    @Test func aHarnessAddedButNotGrantedItsSecretsGetsThem() async throws {
        let f = try await Fixture(pending: [])
        try f.setup().expect(.secrets(harness: "codex"))
        try await f.setup().finish(resuming: true)
        #expect(f.calls == 0)
        #expect(try f.pending == ["secrets:codex"])
        _ = try f.home.update("app") { $0.harnesses = ["claude", "codex"] }
        try await f.setup().finish(resuming: true)
        #expect(try f.home.loadConfig("app").egress?.secrets == ["openai"])
        #expect(try f.pending == nil)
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
        for (answer, terminal, pending) in [("n", true, nil), ("", true, nil), (nil, true, ["secrets:claude"]), ("y", false, ["secrets:claude"])] as [(String?, Bool, [String]?)] {
            let f = try await Fixture(pending: [.secrets(harness: "claude")], open: true)
            await f.dispatcher.setHarnessProfilesForTesting([try JSONDecoder().decode(HarnessProfile.self, from: Data("""
                {"name": "claude", "title": "T", "command": "t", "verified": {"version": "1", "date": "2026-11-03"}, "docs": [],
                 "secrets": [{"name": "anthropic", "delivery": "tmpfs", "file": ".t/cred.json", "hosts": ["api.anthropic.com"]}],
                 "environment": {}, "files": [], "runtime": [], "install": [], "installScript": "", "userNamespaces": false, "notes": []}
                """.utf8))])
            var error: (any Error)?
            do { try await f.setup(answer: answer, terminal: terminal).finish(resuming: false) } catch let e { error = e }
            #expect((error is RPCError) == (pending != nil))
            #expect(try f.pending == pending, "\(answer ?? "end of input")")
            #expect(try f.home.loadConfig("app").egress?.secrets == nil)
        }
    }

    @Test func aStepOfANewerGlovIsKept() async throws {
        let f = try await Fixture()
        _ = try f.home.update("app") { $0.project?.pending = ["later", "remotes"] }
        try await f.setup().finish(resuming: true)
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
        let create = try VMCommand.Create.parse(["app", "--engine", "vz", "--isolated", "--harness", "claude", "--egress", "open"])
        #expect(create.project == nil && create.projectShares.isEmpty)
        let home = GlovHome(path: try shortTempDir())
        defer { try? FileManager.default.removeItem(atPath: home.path) }
        try Data(count: 4096).write(to: URL(fileURLWithPath: home.path + "/cloud.raw"))
        let project = VMConfig.Project(path: "/Users/me/app", sync: .live, pending: ProjectSetupStep.initial(harness: "claude", repository: true))
        let share = VMConfig.Share(name: ProjectAgent.shareName, hostPath: "/Users/me/app", guestPath: "/Users/me/app")
        let config = try await offPool {
            var p = LinuxProvisioner(name: "app", image: home.path + "/cloud.raw", diskSize: 8192)
            p.isolated = true
            p.egressOpen = true
            p.project = project
            p.shares = [share]
            return try p.create(in: home)
        }
        #expect(config.project == project && config.project?.pending == ["secrets:claude", "remotes"])
        #expect(config.shares == [share] && config.egress?.open == true)
    }
}
