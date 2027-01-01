package project

import (
	"fmt"
	"regexp"
	"strconv"
	"strings"
)

// lfsFile is a file's content in Git LFS, which a commit only points to.
type lfsFile struct {
	oid  string // SHA-256
	size int64
}

func (f lfsFile) pointer() string {
	return fmt.Sprintf("version https://git-lfs.github.com/spec/v1\noid sha256:%s\nsize %d", f.oid, f.size)
}

// The scripts run as git aliases, in the shell git brings on Windows too.
// git fetch brings a commit's LFS pointers and not what they point to, and no
// LFS server answers for the guest.
const (
	// lfsPointers prints the small blobs of the commits of $1 that $2 lacks.
	lfsPointers = `!f() { git rev-list --objects --no-object-names --filter=blob:limit=1k "$1" "^$2" |` +
		` git cat-file --batch-check='%(objecttype) %(objectname)' | sed -n 's/^blob //p' | git cat-file --batch; }; f`
	// lfsCopy runs $2 in the guest of the remote URL $1, and stores up to $3
	// bytes of its output as git-lfs does, under their own hash, whatever the
	// guest sent; it prints the pointer to them.
	lfsCopy = `!f() { case "$1" in glov-*:*) eval "$GIT_SSH_COMMAND \"\${1%%:*}\" \"\$2\"" ;; *) sh -c "$2" ;; esac | head -c "$3" | git lfs clean; }; f`
)

var lfsPointer = regexp.MustCompile(`(?m)^[0-9a-f]+ blob [0-9]+\nversion https://git-lfs\.github\.com/spec/v1\noid sha256:([0-9a-f]{64})\nsize ([0-9]{1,15})\n$`)

// lfsFiles are the LFS files of the commits of theirs that ours lacks, none
// when git here does not use LFS: its files stay pointers then.
func (r *Repo) lfsFiles(ours, theirs string) []lfsFile {
	if _, err := r.git("config", "--get-regexp", `^filter\.lfs\.(process|smudge)$`); err != nil {
		return nil
	}
	out, err := r.git("-c", "alias.glov-lfs-pointers="+lfsPointers, "glov-lfs-pointers", theirs, ours)
	if err != nil {
		r.say("warning: cannot look for LFS files: %v", err)
		return nil
	}
	var files []lfsFile
	seen := map[string]bool{}
	for _, m := range lfsPointer.FindAllStringSubmatch(out+"\n", -1) {
		if size, err := strconv.ParseInt(m[2], 10, 64); err == nil && !seen[m[1]] {
			seen[m[1]] = true
			files = append(files, lfsFile{oid: m[1], size: size})
		}
	}
	return files
}

// copyLFS copies files from the guest into the LFS store here. One the guest
// does not have may still come from the project's own LFS server.
func (r *Repo) copyLFS(files []lfsFile) error {
	if len(files) == 0 {
		return nil
	}
	url, err := r.git("config", "--get", "remote."+Remote(r.VM)+".url")
	if err != nil {
		return err
	}
	path := url
	if host, rest, ok := strings.Cut(url, ":"); ok && host == Host(r.VM) {
		path = rest
	}
	for i, f := range files {
		r.say("copying LFS file %d of %d (%s)", i+1, len(files), mib(f.size))
		cat := `cat "$(git -C ` + ShellQuote(path) + ` rev-parse --path-format=absolute --git-common-dir)/lfs/objects/` + f.oid[:2] + "/" + f.oid[2:4] + "/" + f.oid + `"`
		got, err := r.git("-c", "alias.glov-lfs-copy="+lfsCopy, "glov-lfs-copy", url, cat, strconv.FormatInt(f.size+1, 10))
		if err != nil {
			return fmt.Errorf("copying an LFS file from the guest: %w", err)
		}
		if got != f.pointer() {
			r.say("warning: the guest does not have the content of LFS file %s", f.oid[:12])
		}
	}
	return nil
}

func lfsSize(files []lfsFile) (n int64) {
	for _, f := range files {
		n += f.size
	}
	return n
}

func mib(n int64) string { return fmt.Sprintf("%d MiB", (n+(1<<20)-1)>>20) }
