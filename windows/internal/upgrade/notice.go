package upgrade

import (
	"context"
	"encoding/json/v2"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"
)

// NoticeInterval is how often the update notice asks GitHub at most.
const NoticeInterval = 24 * time.Hour

// NoticeTimeout bounds the notice's request, so it never holds glov up.
const NoticeTimeout = 2 * time.Second

// State is update-check.json: when glov last asked and what it saw.
type State struct {
	LastCheck  int64  `json:"last_check"` // Unix seconds
	LatestSeen string `json:"latest_seen"`
}

// StatePath is the notice's state file in the glov home.
func StatePath(home string) string { return filepath.Join(home, "update-check.json") }

// LoadState reads path; a missing or unreadable file is the zero State.
func LoadState(path string) State {
	var s State
	if data, err := os.ReadFile(path); err == nil {
		if json.Unmarshal(data, &s) != nil {
			return State{}
		}
	}
	return s
}

// SaveState writes s to path, replacing it whole; errors are ignored: the
// notice only asks again sooner.
func SaveState(path string, s State) {
	data, err := json.Marshal(s)
	if err != nil {
		return
	}
	tmp := path + ".tmp"
	if os.WriteFile(tmp, data, 0o644) != nil {
		return
	}
	if os.Rename(tmp, path) != nil {
		os.Remove(tmp)
	}
}

// SkipRequested reports whether GLOV_SKIP_UPDATE_CHECK mutes the notice:
// any value but empty, 0 or false.
func SkipRequested(getenv func(string) string) bool {
	v := strings.ToLower(strings.TrimSpace(getenv("GLOV_SKIP_UPDATE_CHECK")))
	return v != "" && v != "0" && v != "false"
}

// noticeCommands are the interactive management commands after which glov
// may print the notice, and agent (glov claude and the like), before whose
// session it goes; streaming and passthrough commands (mcp, exec, ssh, cp,
// guide) never do.
var noticeCommands = []string{"vm", "share", "snapshot", "egress", "secret", "host", "version", "agent"}

// ShouldNotice reports whether glov run with args may print the notice.
// glov claude and the like come as agent claude.
func ShouldNotice(args []string, getenv func(string) string, stderrTerminal bool, version, exe string) bool {
	if SkipRequested(getenv) || !stderrTerminal || getenv("TERM") == "dumb" || IsSourceBuild(exe, version) {
		return false
	}
	if slices.ContainsFunc(args, func(a string) bool {
		return a == "--json" || a == "--help" || a == "-h" || a == "--version"
	}) {
		return false
	}
	var pos []string
	for _, a := range args {
		if !strings.HasPrefix(a, "-") {
			pos = append(pos, a)
		}
	}
	if len(pos) == 0 || !slices.Contains(noticeCommands, pos[0]) {
		return false
	}
	switch {
	case pos[0] == "host" && len(pos) > 1 && (pos[1] == "upgrade" || pos[1] == "update"):
		return false
	case pos[0] == "share" && len(pos) > 1 && pos[1] == "agent": // a background helper
		return false
	}
	return true
}

// Notice is the line telling the user about latest.
func Notice(latest, current string) string {
	return "Update available: glov v" + Normalize(latest) + " (current " + Normalize(current) + ") — run 'glov host upgrade'"
}

// fetcher is what CheckNotice needs of a Client.
type fetcher interface {
	FetchRelease(ctx context.Context, tag string) (Release, error)
}

// CachedNotice is the notice for the release the last check saw, however
// long ago, or "". It never asks GitHub.
func CachedNotice(current, statePath string) string {
	if latest := LoadState(statePath).LatestSeen; latest != "" && IsNewer(latest, current) {
		return Notice(latest, current)
	}
	return ""
}

// CheckNotice returns the notice to print, or "". It asks GitHub at most
// once per NoticeInterval, remembering the answer at statePath; a failed
// request stays silent and is retried the next time.
func CheckNotice(ctx context.Context, f fetcher, current, statePath string, now time.Time) string {
	s := LoadState(statePath)
	if s.LastCheck > 0 && now.Sub(time.Unix(s.LastCheck, 0)) < NoticeInterval {
		return CachedNotice(current, statePath)
	}
	ctx, cancel := context.WithTimeout(ctx, NoticeTimeout)
	defer cancel()
	r, err := f.FetchRelease(ctx, "")
	if err != nil {
		return ""
	}
	latest := Normalize(r.TagName)
	SaveState(statePath, State{LastCheck: now.Unix(), LatestSeen: latest})
	if IsNewer(latest, current) {
		return Notice(latest, current)
	}
	return ""
}
