// Package upgrade checks GitHub Releases for a newer glov for Windows,
// downloads and verifies its archive, and unpacks it for glov host install;
// it also keeps the once-a-day update notice's state.
package upgrade

import (
	"cmp"
	"slices"
	"strconv"
	"strings"
)

// semver is a release version: major.minor.patch with optional prerelease
// identifiers; build metadata (+...) is ignored.
type semver struct {
	core       [3]int
	prerelease []string
}

func parseSemver(raw string) (semver, bool) {
	s := strings.TrimPrefix(strings.TrimSpace(raw), "v")
	s, _, _ = strings.Cut(s, "+")
	core, pre, hasPre := strings.Cut(s, "-")
	parts := strings.Split(core, ".")
	if len(parts) != 3 {
		return semver{}, false
	}
	var v semver
	for i, p := range parts {
		if p == "" || strings.Trim(p, "0123456789") != "" {
			return semver{}, false
		}
		n, err := strconv.Atoi(p)
		if err != nil {
			return semver{}, false
		}
		v.core[i] = n
	}
	if hasPre {
		v.prerelease = strings.Split(pre, ".")
		if slices.Contains(v.prerelease, "") {
			return semver{}, false
		}
	}
	return v, true
}

func (a semver) compare(b semver) int {
	if c := slices.Compare(a.core[:], b.core[:]); c != 0 {
		return c
	}
	switch {
	case len(a.prerelease) == 0 && len(b.prerelease) == 0:
		return 0
	case len(a.prerelease) == 0:
		return 1 // a release comes after its prereleases
	case len(b.prerelease) == 0:
		return -1
	}
	for i := range min(len(a.prerelease), len(b.prerelease)) {
		x, y := a.prerelease[i], b.prerelease[i]
		if x == y {
			continue
		}
		nx, errx := strconv.Atoi(x)
		ny, erry := strconv.Atoi(y)
		switch {
		case errx == nil && erry == nil:
			return cmp.Compare(nx, ny)
		case errx == nil:
			return -1 // numeric identifiers sort first
		case erry == nil:
			return 1
		}
		return strings.Compare(x, y)
	}
	return cmp.Compare(len(a.prerelease), len(b.prerelease))
}

// IsNewer reports whether candidate is a later release than current; false
// when either does not parse.
func IsNewer(candidate, current string) bool {
	c, ok1 := parseSemver(candidate)
	cur, ok2 := parseSemver(current)
	return ok1 && ok2 && c.compare(cur) > 0
}

// Normalize drops a leading v and any build metadata: v0.4.0+v0.4.0 is 0.4.0.
func Normalize(raw string) string {
	s := strings.TrimPrefix(strings.TrimSpace(raw), "v")
	s, _, _ = strings.Cut(s, "+")
	return s
}

// IsDevBuild reports whether version is not a tagged release: dev, -dirty,
// unparsable, or build metadata other than the release's own tag (a
// release is built from its tag, so git describe gives 0.4.0+v0.4.0).
func IsDevBuild(version string) bool {
	v := strings.TrimSpace(version)
	if v == "" || v == "dev" || strings.Contains(v, "-dirty") {
		return true
	}
	if _, ok := parseSemver(v); !ok {
		return true
	}
	if _, meta, ok := strings.Cut(v, "+"); ok {
		norm := Normalize(v)
		return meta != norm && meta != "v"+norm
	}
	return false
}

// IsSourceBuild reports whether the glov at exe must not replace itself: a
// development build, or one run from a .build folder of the repository.
func IsSourceBuild(exe, version string) bool {
	if IsDevBuild(version) {
		return true
	}
	// Either separator, so the check reads a Windows path the same on any OS.
	isSep := func(r rune) bool { return r == '/' || r == '\\' }
	return slices.ContainsFunc(strings.FieldsFunc(exe, isSep), func(part string) bool { return strings.EqualFold(part, ".build") })
}
