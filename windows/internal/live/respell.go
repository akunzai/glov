package live

import (
	"maps"
	"path"
	"slices"
	"strings"
)

// respeller is a side whose folder finds a name in any case, so that it holds
// only one of Src and src. Carried over as a removal and a new file, as any
// other rename, a rename from one to the other would meet itself: the folder
// stays while an excluded or open file is in it, and takes no new name then.
type respeller interface {
	// Respell renames from to to, which differs only in the case of its last
	// name. It reports false when the folder holds the two apart after all.
	Respell(from, to string) (bool, error)
}

// respell renames on the host what the guest has renamed only in case, with
// everything below it, and moves host and the base along. What the host cannot
// rename now is Held in host, under both names, so the round leaves it alone.
func (e *Engine) respell(host, guest Snapshot, cands, busy map[string]bool) error {
	r, ok := e.Host.(respeller)
	if !ok {
		return nil
	}
	e.respelling = nil
	var made []string // only in the guest
	for p := range guest {
		if host.at(p) == nil && e.Base.at(p) == nil {
			made = append(made, p)
		}
	}
	if len(made) == 0 {
		return nil
	}
	folded := map[string]string{} // the base's names by their lower case
	for p := range e.Base {
		folded[strings.ToLower(p)] = path.Base(p)
	}
	gitHolds := func(p string) bool {
		gd, ok := e.gitDir(p)
		return ok && (busy[gd] || strings.HasSuffix(p, ".lock"))
	}
	slices.Sort(made) // a directory before what it holds
	for _, p := range made {
		was, ok := folded[strings.ToLower(p)]
		if !ok || was == path.Base(p) || host.at(p) != nil {
			continue
		}
		from := path.Join(path.Dir(p), was)
		if e.Base.at(from) == nil || gitHolds(from) || gitHolds(p) {
			continue
		}
		if err := e.stat([]string{from}, host, guest); err != nil {
			return err
		}
		h := host.at(from)
		if h == nil || h.Other || guest.at(from) != nil || covered(host, from, isOther) || covered(guest, p, isOther) {
			continue // not a rename, or out of the sync
		}
		if h.Dir {
			if err := e.subtree(from, host, guest, cands); err != nil {
				return err
			}
		}
		var done bool
		var err error
		// GitDirs names a git directory by its old name, and its protection
		// hangs on that.
		if slices.ContainsFunc(e.GitDirs, func(g string) bool { return g == from || strings.HasPrefix(g, from+"/") }) {
			err = ErrHeld
		} else {
			done, err = r.Respell(from, p)
		}
		if err != nil {
			if e.respelling == nil {
				e.respelling = map[string]string{}
			}
			e.respelling[from] = p
			held := State{Other: true, Held: true}
			host[from], host[p] = held, held
			cands[from] = true
			continue
		}
		if !done {
			continue
		}
		for _, s := range []Snapshot{host, e.Base} {
			for _, q := range slices.Collect(maps.Keys(s)) {
				if rest, ok := strings.CutPrefix(q, from); ok && (rest == "" || rest[0] == '/') {
					s[p+rest] = s[q]
					delete(s, q)
					cands[p+rest] = true
				}
			}
		}
	}
	return nil
}
