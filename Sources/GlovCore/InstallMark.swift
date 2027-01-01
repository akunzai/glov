/// A file in the guest user's home from before a harness's install until all of it is done: the harness's command, which
/// comes first, does not show that the tools, the host config and the links of the conversation records came too.
public enum InstallMark {
    private static func path(_ harness: String) -> String { "/home/\(CloudInitSeed.user)/.local/state/glov/installing-\(harness)" }

    /// Run as the guest user.
    public static func begin(_ harnesses: [String]) -> [String] {
        ["/bin/sh", "-c", "mkdir -p \"${1%/*}\" && touch \"$@\"", "sh"] + harnesses.map(path)
    }
    public static func end(_ harnesses: [String]) -> [String] { ["rm", "-f"] + harnesses.map(path) }

    /// Exits 0 when `harness`, whose command is `command`, is installed whole.
    public static func check(_ harness: String, command: String) -> [String] {
        ["/bin/sh", "-c", "[ -x \"$1\" ] && [ ! -e \"$2\" ]", "sh", "/usr/local/bin/" + command, path(harness)]
    }
}
