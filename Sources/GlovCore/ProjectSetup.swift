/// A step of setting up a project's VM (`glov <harness>`) that comes after its creation, and may ask the owner. vm.json
/// keeps the ones not done yet (`VMConfig.Project.pending`), so that the next run finishes them.
public enum ProjectSetupStep: Equatable, Sendable {
    /// Grant the stored secrets of a harness, by profile name.
    case secrets(harness: String)
    /// Offer the repositories of the project's git remotes.
    case remotes

    /// The steps a new VM starts with. A project outside git has no remotes.
    public static func initial(harness: String, repository: Bool) -> [ProjectSetupStep] {
        [.secrets(harness: harness)] + (repository ? [.remotes] : [])
    }

    /// Nil for a step of a newer glov, which this one leaves alone.
    public init?(_ text: String) {
        if text == "remotes" {
            self = .remotes
        } else if text.hasPrefix("secrets:") {
            self = .secrets(harness: String(text.dropFirst("secrets:".count)))
        } else {
            return nil
        }
    }

    /// As in vm.json.
    public var text: String {
        switch self {
        case .secrets(let harness): "secrets:" + harness
        case .remotes: "remotes"
        }
    }

    /// What a run that finishes it says it does.
    public var summary: String {
        switch self {
        case .secrets(let harness): "\(harness)'s secrets"
        case .remotes: "the repositories of the git remotes"
        }
    }
}

extension VMConfig.Project {
    /// Records `step` as still to do.
    public mutating func expect(_ step: ProjectSetupStep) {
        if pending?.contains(step.text) != true { pending = (pending ?? []) + [step.text] }
    }

    /// Records `step` as done.
    public mutating func finish(_ step: ProjectSetupStep) { pending?.removeAll { $0 == step.text } }

    /// Whether `step` is still to do. Without a record, as an older glovd leaves it, nothing says it is not.
    public func awaits(_ step: ProjectSetupStep) -> Bool { pending?.contains(step.text) ?? true }

    /// Ends each pending step that gives something the change from `before` to `after` took away: a secret of the step's
    /// harness, or for the git remotes a repository, a git secret or a host of one. The next run would give it again
    /// without asking. `git` are the defined git secrets.
    public mutating func endSteps(from before: VMConfig.Egress, to after: VMConfig.Egress, profiles: [HarnessProfile], git: [GitSignIn.Entry]) {
        func gone(_ old: [String]?, _ now: [String]?) -> Set<String> { Set(old ?? []).subtracting(now ?? []) }
        let secrets = gone(before.secrets, after.secrets)
        let hosts = Set(gone(before.allow, after.allow).compactMap(EgressPolicy.canonical))
        let remotes = !gone(before.repos, after.repos).isEmpty
            || git.contains { secrets.contains($0.name) || !hosts.isDisjoint(with: $0.hosts) }
        pending?.removeAll { text in
            switch ProjectSetupStep(text) {
            case .remotes: remotes
            case .secrets(let harness): profiles.first { $0.name == harness }?.secrets.contains { secrets.contains($0.name) } == true
            case nil: false
            }
        }
    }
}
