package live

import (
	"bytes"
	"crypto/sha1"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"io"
	"path"
)

// git status writes the index again with new file times. Taken for a change,
// that would undo a git switch, add or merge the other side made meanwhile:
// so an index both sides changed is compared by what it stages.

// maxIndex is the largest index read to compare it.
const maxIndex = 256 << 20

// unknownIndex stands for an index staged cannot read.
const unknownIndex = "?"

func (e *Engine) isIndex(p string, st *State) bool {
	_, ok := e.gitDir(p)
	return ok && path.Base(p) == "index" && st != nil && !st.Dir && !st.Other
}

// indexChanged is which sides changed p, which both wrote since the base b:
// of a git index, one that stages what the base did is no change.
func (e *Engine) indexChanged(p string, h, g, b *State) (host, guest bool) {
	if !e.isIndex(p, h) || !e.isIndex(p, g) || b == nil || b.Index == "" || b.Index == unknownIndex {
		return true, true
	}
	hi, gi := stagedOn(e.Host, p, h), stagedOn(e.Guest, p, g)
	if hi == unknownIndex || gi == unknownIndex {
		return true, true
	}
	host, guest = hi != b.Index, gi != b.Index
	if !host && !guest {
		return true, false // either will do
	}
	return host, guest
}

// stagedBase is the base's Index for p once both sides hold st.
func (e *Engine) stagedBase(p string, st *State) string {
	if !e.isIndex(p, st) {
		return ""
	}
	if b := e.Base.at(p); b != nil && b.Hash == st.Hash && b.Index != "" {
		return b.Index
	}
	// A side may have written its own again already.
	if i := stagedOn(e.Host, p, st); i != unknownIndex {
		return i
	}
	return stagedOn(e.Guest, p, st)
}

// stagedOn is staged of the index p on s, which has to be the file st.
func stagedOn(s Side, p string, st *State) string {
	r, err := s.Open(p)
	if err != nil {
		return unknownIndex
	}
	defer r.Close()
	b, err := io.ReadAll(io.LimitReader(r, maxIndex+1))
	if err != nil || len(b) > maxIndex {
		return unknownIndex
	}
	if sum := sha256.Sum256(b); hex.EncodeToString(sum[:]) != st.Hash {
		return unknownIndex
	}
	return staged(b)
}

// staged is a digest of what the git index b stages: each entry's mode,
// object, flags and path, without the file times and sizes beside them
// (https://git-scm.com/docs/index-format). It is unknownIndex for anything
// else, and for a split index, whose entries are in another file.
func staged(b []byte) string {
	if len(b) < 12+sha1.Size || string(b[:4]) != "DIRC" {
		return unknownIndex
	}
	version, count := binary.BigEndian.Uint32(b[4:]), binary.BigEndian.Uint32(b[8:])
	if version < 2 || version > 4 {
		return unknownIndex
	}
	size := sha1.Size
	if sum := sha1.Sum(b[:len(b)-size]); !bytes.Equal(sum[:], b[len(b)-size:]) && !bytes.Equal(b[len(b)-size:], make([]byte, size)) { // zeros: index.skipHash
		size = sha256.Size
		if len(b) < 12+size {
			return unknownIndex
		}
		if sum := sha256.Sum256(b[:len(b)-size]); !bytes.Equal(sum[:], b[len(b)-size:]) {
			return unknownIndex
		}
	}
	const stat = 40 // times, device, inode, mode, owner and size
	digest := sha256.New()
	at, end := 12, len(b)-size
	var name []byte
	for range count {
		start := at
		if end-at < stat+size+2 {
			return unknownIndex
		}
		digest.Write(b[at+24 : at+28]) // mode
		at += stat
		digest.Write(b[at : at+size+2])
		extended := b[at+size]&0x40 != 0
		at += size + 2
		if extended {
			if end-at < 2 {
				return unknownIndex
			}
			digest.Write(b[at : at+2])
			at += 2
		}
		if version == 4 { // the path before, less so many bytes, and what follows them
			drop, n := offset(b[at:end])
			if n == 0 || drop > uint64(len(name)) {
				return unknownIndex
			}
			at += n
			name = name[:len(name)-int(drop)]
		} else {
			name = name[:0]
		}
		n := bytes.IndexByte(b[at:end], 0)
		if n < 0 {
			return unknownIndex
		}
		name = append(name, b[at:at+n]...)
		at += n + 1
		if version < 4 { // padded with NULs to a multiple of 8
			at = start + (at-start+7)/8*8
			if at > end {
				return unknownIndex
			}
		}
		digest.Write(name)
		digest.Write([]byte{0})
	}
	for at < end { // the extensions
		if end-at < 8 || string(b[at:at+4]) == "link" {
			return unknownIndex
		}
		n := uint64(binary.BigEndian.Uint32(b[at+4:]))
		if n > uint64(end-at-8) {
			return unknownIndex
		}
		at += 8 + int(n)
	}
	return hex.EncodeToString(digest.Sum(nil))
}

// offset reads git's offset varint (git's decode_varint) and its length, 0 if
// there is none.
func offset(b []byte) (v uint64, n int) {
	for n < len(b) && n < 9 {
		c := b[n]
		n++
		v = v<<7 | uint64(c&0x7f)
		if c&0x80 == 0 {
			return v, n
		}
		v++
	}
	return 0, 0
}
