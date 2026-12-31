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
    public mutating func finish(_ step: ProjectSetupStep) {
        pending?.removeAll { $0 == step.text }
        if pending?.isEmpty == true { pending = nil }
    }
}
