import Foundation
import GlovCore
import GlovDaemonAPI

/// Does the steps of a project VM's setup that vm.json records as pending, and records each as done. A step that fails,
/// is interrupted or gets no answer stays pending; it may have taken effect in part, so every step can be done again.
struct ProjectSetup {
    let vm: String
    let project: String
    let home: GlovHome
    /// Whether the owner can be asked, by `ask`: prints a question and reads the answer, nil at the end of the input.
    let terminal: Bool
    let ask: (_ question: String) -> String?
    let allowRemotes: Bool
    let allowPlainSecrets: Bool
    let say: (_ line: String) -> Void
    /// A call to glovd.
    let call: (_ method: String, _ params: JSONValue) async throws -> JSONValue

    /// `line` as an answer: nil without its line end, since the input ended before Enter.
    static func answer(_ line: String?) -> String? { line?.last?.isNewline == true ? line : nil }

    /// The shares of a live project's VM: the project, and the repository of a worktree, whose `.git` names it. Checked
    /// before the VM is created.
    static func shares(project: String, sync: VMConfig.Project.Sync, home: GlovHome) throws -> [VMConfig.Share] {
        guard sync == .live else { return [] }
        // Same path in the guest, which `glov share add` refuses (/Users is not a mount root).
        var shares = [try ProjectShare.samePath(project, name: ProjectAgent.shareName, home: home)]
        if let git = ProjectAgent.gitDirectory(project: project) {
            shares.append(try ProjectShare.samePath(git, name: ProjectAgent.gitShareName, home: home))
        }
        return shares
    }

    /// Does every pending step but the secrets of a harness the VM does not have yet, which wait for the run that adds it.
    /// A failure ends the run, except for the secrets of a harness other than `wanted`, the one asked for: those are left
    /// pending with a warning.
    func finish(resuming: Bool, wanted: String) async throws {
        let config = try home.loadConfig(vm)
        let steps = (config.project?.pending ?? []).compactMap(ProjectSetupStep.init).filter { step in
            if case .secrets(let harness) = step { return config.harnesses?.contains(harness) == true }
            return true
        }
        guard !steps.isEmpty else { return }
        if resuming { say("finishing the setup of \(vm): \(steps.map(\.summary).joined(separator: ", "))") }
        for step in steps {
            do { try await complete(step, resuming: resuming) } catch {
                guard case .secrets(let harness) = step, harness != wanted, !(error is CancellationError) else { throw error }
                say("warning: \(step.summary): \(error); the next run tries again")
            }
        }
    }

    /// Records `step` as pending. A VM made before projects were recorded keeps no record.
    func expect(_ step: ProjectSetupStep) throws {
        _ = try home.update(vm) { $0.project?.expect(step) }
    }

    /// Adds `harness` with `add` and grants its secrets, pending from before: `add` may fail or be interrupted after the
    /// harness is there.
    func add(_ harness: String, _ add: () async throws -> Void) async throws {
        try expect(.secrets(harness: harness))
        try await add()
        try await complete(.secrets(harness: harness))
    }

    /// Does `step`, and records it as done unless nobody answered its question or the step ended meanwhile
    /// (`stillPending`).
    func complete(_ step: ProjectSetupStep, resuming: Bool = false) async throws {
        guard try stillPending(step) else { return }
        let done = switch step {
        case .secrets(let harness): try await grantStoredSecrets(try HarnessProfile.named(harness))
        case .remotes: try await allowProjectRepos(resuming: resuming)
        }
        if done { _ = try home.update(vm) { $0.project?.finish(step) } }
    }

    /// Whether `step` is still to do: another run may have done it, or the owner may have taken back what it gives, which
    /// ends it.
    private func stillPending(_ step: ProjectSetupStep) throws -> Bool {
        guard try home.loadConfig(vm).project?.awaits(step) == false else { return true }
        say("\(step.summary): done or taken back meanwhile, so left as it is")
        return false
    }

    /// Grants the profile's secrets that the owner has stored, and says which are not. False when the step ended meanwhile.
    private func grantStoredSecrets(_ profile: HarnessProfile) async throws -> Bool {
        let defined = Set(try await secrets().map(\.name))
        let grant = profile.secrets.map(\.name).filter(defined.contains)
        if !grant.isEmpty {
            guard try stillPending(.secrets(harness: profile.name)) else { return false }
            var answered = false, allowed = false
            do {
                try await confirmingPlainSecrets(
                    allow: allowPlainSecrets, isTerminal: terminal,
                    ask: { warning in
                        let answer = ask("warning: \(warning)\nallow that? [y/N] ")
                        answered = answer != nil
                        return answer
                    }
                ) { allow in
                    allowed = allow
                    _ = try await call(Method.secretGrant, Params.SecretGrant(vm: vm, names: grant, allowPlainSecrets: allow ? true : nil))
                }
                say("granted \(grant.joined(separator: ", ")) to \(vm)")
            } catch where answered && !allowed {
                say("not granted; glov secret grant \(vm) \(grant.joined(separator: " ")) --allow-plain-secrets does it by hand")
            }
        }
        let missing = profile.secrets.map(\.name).filter { !defined.contains($0) }
        if !missing.isEmpty {
            say("not stored yet: \(missing.joined(separator: ", ")); glov secret set <name> --host <host>, then glov secret grant \(vm) <name> "
                + "(or glov secret login \(vm) \(profile.name) for a subscription)")
        }
        return true
    }

    /// Lets the VM reach the repositories of the project's remotes, grants the git secrets of their hosts and allows
    /// those hosts, once the owner confirms (`ProjectRemotes`). False when nobody answered or the step ended meanwhile.
    private func allowProjectRepos(resuming: Bool) async throws -> Bool {
        let repos = ProjectAgent.remoteRepos(project: project)
        guard !repos.isEmpty else { return true }
        let store = ProjectRemotes(home: home.path)
        let known = store.confirmed(project)
        let hosts = Set(repos.map(\.host))
        let git = try await secrets().filter { s in
            guard let f = s.forge.flatMap(Forge.init(rawValue:)) else { return false }
            return !hosts.isDisjoint(with: GitSignIn.Entry(name: s.name, forge: f, hosts: s.hosts).gitHosts)
        }
        let allow = git.flatMap(\.hosts).reduce(into: [String]()) { if !$0.contains($1) { $0.append($1) } }
        let anyNew = repos.contains { !known.contains($0.text) }
        say("the project's git remotes name\(anyNew ? " (new: not confirmed for this project before; a guest may have added it)" : ""):")
        for r in repos { say("  \(known.contains(r.text) ? "" : "new: ")\(r.text)") }
        if !git.isEmpty { say("  git sign-in \(git.map(\.name).joined(separator: ", ")), allowing \(allow.joined(separator: ", "))") }
        // The guest of a live project writes its .git/config, and an earlier run started it: only an answer to this list
        // covers a new remote then, not a flag typed without seeing it.
        let guestMayHaveAdded = try anyNew && home.loadConfig(vm).project?.sync == .live
        let apply = ProjectRemotes.apply(anyNew: anyNew, isTerminal: terminal, allowFlag: allowRemotes && !(resuming && guestMayHaveAdded)) {
            ask("let \(vm) reach them? [\(anyNew ? "y/N" : "Y/n")] ")
        }
        guard let apply else {
            say(terminal ? "not answered; the next run asks again"
                : guestMayHaveAdded
                    ? "not applied without a terminal; run in a terminal, where glov asks again (--allow-remotes does not cover a new remote once the guest of a live project has run)"
                    : "not applied without a terminal; run with --allow-remotes, or in a terminal, where glov asks again")
            return false
        }
        guard apply else {
            say("not applied; glov secret repos \(vm) add <repo> and glov secret grant \(vm) <secret> do it by hand")
            return true
        }
        guard try stillPending(.remotes) else { return false }
        if allowRemotes { for r in repos where !known.contains(r.text) { say("warning: applying new remote \(r.text)") } }
        _ = try await call(Method.secretRepos, Params.SecretRepos(vm: vm, add: repos.map(\.text)))
        if !git.isEmpty {
            _ = try await call(Method.secretGrant, Params.SecretGrant(vm: vm, names: git.map(\.name)))
            _ = try await call(Method.egressAllow, Params.Egress(vm: vm, hosts: allow))
        }
        try store.confirm(project, repos)
        say("\(vm) may reach \(repos.map(\.text).joined(separator: ", ")) (glov secret repos \(vm) to change)")
        return true
    }

    private func secrets() async throws -> [Results.Secret] {
        try await call(Method.secretList, Params.Secret()).decode(Results.Secrets.self).secrets
    }

    private func call(_ method: String, _ params: some Encodable) async throws -> JSONValue {
        try await call(method, try JSONValue(encoding: params))
    }
}
