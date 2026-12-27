package harness

import (
	"cmp"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
)

// The owner's harness config on the host (Profile.HostConfig) is copied
// into an isolated VM one way, as plain files: links and junctions are
// followed, so a skill linked from elsewhere arrives as a real directory,
// and a broken link or a cycle is left out and named. Credentials are never
// copied: a file of such a name inside a copied directory is left out.

// CredentialNames hold sign-ins or tokens, wherever they are.
var CredentialNames = []string{".credentials.json", "auth.json", "antigravity-oauth-token", "oauth_creds.json", "credentials.json", ".env"}

// The most a copy holds, so a stray tree cannot fill the guest:
// MaxHostConfigFiles, and DefaultHostConfigMiB unless the environment
// variable HostConfigMiBKey says otherwise.
const (
	MaxHostConfigFiles   = 10_000
	DefaultHostConfigMiB = 256
	HostConfigMiBKey     = "GLOV_HOST_CONFIG_MAX_MIB"
)

// HostConfigMiB is the limit in MiB for value, what HostConfigMiBKey holds.
// It refuses one that is no whole number from 1 to 1048576.
func HostConfigMiB(value string) (int, error) {
	if value == "" {
		return DefaultHostConfigMiB, nil
	}
	n, err := strconv.ParseUint(value, 10, 32)
	if err != nil || n < 1 || n > 1<<20 {
		return 0, fmt.Errorf("%s=%s: give a whole number of MiB from 1 to %d", HostConfigMiBKey, value, 1<<20)
	}
	return int(n), nil
}

// Copied is one host config copy StageHostConfig made.
type Copied struct {
	Guest        string
	Files, Bytes int
}

// HostConfigReport is what StageHostConfig did: the copies made, and what
// it left out, with why.
type HostConfigReport struct {
	Copied  []Copied
	Skipped []string
}

// HostCopies is the profiles' HostConfig, each guest path once.
func HostCopies(profiles []Profile) []HostCopy {
	var out []HostCopy
	for _, p := range profiles {
		for _, c := range p.HostConfig {
			if !slices.ContainsFunc(out, func(o HostCopy) bool { return o.Guest == c.Guest }) {
				out = append(out, c)
			}
		}
	}
	return out
}

// ExpandHostCopies is copies with each one that leaves something out
// (Except) replaced by one for every other entry of its directory below
// hostHome. Names compare without case, as Windows does.
func expandHostCopies(copies []HostCopy, hostHome string) []HostCopy {
	var out []HostCopy
	for _, c := range copies {
		if len(c.Except) == 0 {
			out = append(out, c)
			continue
		}
		entries, _ := os.ReadDir(filepath.Join(hostHome, filepath.FromSlash(c.Host))) // sorted by name
		for _, e := range entries {
			if !slices.ContainsFunc(c.Except, func(x string) bool { return strings.EqualFold(x, e.Name()) }) {
				out = append(out, HostCopy{Host: c.Host + "/" + e.Name(), Guest: c.Guest + "/" + e.Name()})
			}
		}
	}
	return out
}

const removeCopiesScript = `while [ $# -ge 2 ]; do
  d=$1; n=$2; shift 2
  if [ "$n" = 0 ]; then rm -rf -- "$d" || exit 1; continue; fi
  if [ -L "$d" ]; then echo "$d is a link in the VM: remove the link, or pass --no-host-config" >&2; exit 1; fi
  keep=
  while [ "$n" -gt 0 ]; do keep="$keep/$1/"; shift; n=$((n - 1)); done
  for f in "$d"/* "$d"/.[!.]* "$d"/..?*; do
    case "$keep" in *"/${f##*/}/"*) continue ;; esac
    rm -rf -- "$f" || exit 1
  done
done
`

// RemoveHostCopies is the command that removes the earlier copies of copies
// below guestHome in the guest, but not what an Except names. A guest
// directory with an Except that is a link is refused before anything is
// removed: it may lead to a share, whose files are the host's own.
func RemoveHostCopies(copies []HostCopy, guestHome string) []string {
	argv := []string{"sh", "-c", removeCopiesScript, "sh"}
	for _, c := range slices.SortedStableFunc(slices.Values(copies), func(a, b HostCopy) int {
		return cmp.Compare(min(len(b.Except), 1), min(len(a.Except), 1))
	}) {
		argv = append(argv, guestHome+"/"+c.Guest, strconv.Itoa(len(c.Except)))
		argv = append(argv, c.Except...)
	}
	return argv
}

// StageHostConfig copies each of copies that exists below hostHome into
// staging/<guest path>, links followed. What an Except names is left
// out wherever a link leads to it. It fails past maxMiB or
// MaxHostConfigFiles in all.
func StageHostConfig(copies []HostCopy, hostHome, staging string, maxMiB int) (HostConfigReport, error) {
	var rep HostConfigReport
	files, bytes := 0, 0
	var excepted []string
	for _, c := range copies {
		for _, x := range c.Except {
			if real, err := finalPath(filepath.Join(hostHome, filepath.FromSlash(c.Host), x)); err == nil {
				excepted = append(excepted, strings.ToLower(real))
			}
		}
	}
	isExcepted := func(real string) bool {
		real = strings.ToLower(real)
		return slices.ContainsFunc(excepted, func(x string) bool {
			return real == x || strings.HasPrefix(real, x+string(filepath.Separator))
		})
	}
	for _, c := range expandHostCopies(copies, hostHome) {
		source := filepath.Join(hostHome, filepath.FromSlash(c.Host))
		if _, err := os.Lstat(source); err != nil {
			continue
		}
		cf, cb := 0, 0
		// seen holds the real paths of the directories above, so a link
		// back up is a cycle.
		var copyTree func(from, to, shown string, seen []string) error
		copyTree = func(from, to, shown string, seen []string) error {
			real, err := finalPath(from)
			if err != nil {
				rep.Skipped = append(rep.Skipped, "~/"+shown+" (broken link)")
				return nil
			}
			if isExcepted(real) {
				rep.Skipped = append(rep.Skipped, "~/"+shown+" (never copied)")
				return nil
			}
			fi, err := os.Stat(real)
			if err != nil {
				rep.Skipped = append(rep.Skipped, "~/"+shown+" (broken link)")
				return nil
			}
			if strings.EqualFold(path.Base(shown), ".git") {
				rep.Skipped = append(rep.Skipped, "~/"+shown+" (never copied)")
				return nil
			}
			if slices.ContainsFunc(CredentialNames, func(n string) bool { return strings.EqualFold(n, path.Base(shown)) }) {
				rep.Skipped = append(rep.Skipped, "~/"+shown+" (credentials)")
				return nil
			}
			if fi.IsDir() {
				if slices.Contains(seen, real) {
					rep.Skipped = append(rep.Skipped, "~/"+shown+" (link cycle)")
					return nil
				}
				if err := os.MkdirAll(to, 0o700); err != nil {
					return err
				}
				entries, err := os.ReadDir(real)
				if err != nil {
					return err
				}
				for _, e := range entries { // sorted by name
					if err := copyTree(filepath.Join(real, e.Name()), filepath.Join(to, e.Name()), shown+"/"+e.Name(), append(slices.Clone(seen), real)); err != nil {
						return err
					}
				}
				return nil
			}
			if !fi.Mode().IsRegular() {
				rep.Skipped = append(rep.Skipped, "~/"+shown+" (not a file)")
				return nil
			}
			files++
			bytes += int(fi.Size())
			if files > MaxHostConfigFiles || bytes > maxMiB<<20 {
				return fmt.Errorf("the host config is over %d files or %d MiB at ~/%s; copy less, raise the MiB with %s, or pass --no-host-config",
					MaxHostConfigFiles, maxMiB, shown, HostConfigMiBKey)
			}
			if err := os.MkdirAll(filepath.Dir(to), 0o700); err != nil {
				return err
			}
			if err := copyFile(real, to); err != nil {
				return err
			}
			cf++
			cb += int(fi.Size())
			return nil
		}
		if err := copyTree(source, filepath.Join(staging, filepath.FromSlash(c.Guest)), c.Host, nil); err != nil {
			return rep, err
		}
		if cf > 0 {
			rep.Copied = append(rep.Copied, Copied{Guest: c.Guest, Files: cf, Bytes: cb})
		}
	}
	return rep, nil
}

func copyFile(from, to string) error {
	in, err := os.Open(from)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.OpenFile(to, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if errors.Is(err, fs.ErrExist) {
		return fmt.Errorf("%s is copied twice", to)
	}
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		out.Close()
		return err
	}
	return out.Close()
}
