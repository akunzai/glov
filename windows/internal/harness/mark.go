package harness

// An install mark is a file in the guest user's home from before a harness's
// install until all of it is done: the harness's command, which comes first,
// does not show that the tools, the host config and the links of the
// conversation records came too.
func markPaths(profiles []Profile) []string {
	var paths []string
	for _, p := range profiles {
		paths = append(paths, "/home/glov/.local/state/glov/installing-"+p.Name)
	}
	return paths
}

// BeginInstall is run as the guest user, as is EndInstall.
func BeginInstall(profiles []Profile) []string {
	return append([]string{"/bin/sh", "-c", `mkdir -p "${1%/*}" && touch "$@"`, "sh"}, markPaths(profiles)...)
}

func EndInstall(profiles []Profile) []string {
	return append([]string{"rm", "-f"}, markPaths(profiles)...)
}

// CheckInstalled exits 0 when p is installed whole.
func CheckInstalled(p Profile) []string {
	return append([]string{"/bin/sh", "-c", `[ -x "$1" ] && [ ! -e "$2" ]`, "sh", "/usr/local/bin/" + p.Command}, markPaths([]Profile{p})...)
}
