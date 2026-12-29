package vhdx

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"iter"
	"os"
	"slices"
	"strings"
	"unicode/utf16"
)

// Parts of the VHDX format ([MS-VHDX]), GUIDs as they are on disk.
var (
	metadataRegion = []byte("\x06\xa2\x7c\x8b\x90\x47\x9a\x4b\xb8\xfe\x57\x5f\x05\x0f\x88\x6e")
	parentLocator  = []byte("\x2d\x5f\xd3\xa8\x0b\xb3\x4d\x45\xab\xf7\xd3\xd8\x48\x34\xab\x0c")
	headers        = []int64{64 << 10, 128 << 10}
	regionTables   = []int64{192 << 10, 256 << 10}
)

const (
	tableSize  = 64 << 10 // of a region or metadata table
	headerArea = 1 << 20  // before the first region
	maxLog     = 4 << 20  // glov's disks have 1 MiB
)

var le = binary.LittleEndian

var errFormat = errors.New("not a VHDX file glov can read")

// Parents returns every path the disk at path gives for its parent disk,
// absolute or relative to its own folder, none for a disk without a parent.
// It reads the file itself: Windows looks for the parent, on another computer
// too, whenever it opens a disk, even one opened alone.
func Parents(path string) ([]string, error) {
	parents, err := readParents(path)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	return parents, nil
}

func readParents(path string) ([]string, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	read := func(off, n int64) ([]byte, error) {
		b := make([]byte, n)
		if _, err := f.ReadAt(b, off); err != nil {
			return nil, fmt.Errorf("%w: %w", errFormat, err)
		}
		return b, nil
	}
	id, err := read(0, 8)
	if err != nil {
		return nil, err
	}
	if string(id) != "vhdxfile" {
		return nil, errFormat
	}
	var parents []string
	var metadata []span
	for _, off := range regionTables {
		regions, err := read(off, tableSize)
		if err != nil {
			return nil, err
		}
		if string(regions[:4]) != "regi" {
			continue
		}
		for e := range entries(regions[16:], le.Uint32(regions[8:])) {
			if !bytes.Equal(e[:16], metadataRegion) {
				continue
			}
			region := span{le.Uint64(e[16:]), uint64(le.Uint32(e[24:]))}
			if slices.Contains(metadata, region) {
				continue // the table's copy
			}
			metadata = append(metadata, region)
			table, err := read(int64(region.off), tableSize)
			if err != nil {
				return nil, err
			}
			if string(table[:8]) != "metadata" {
				return nil, errFormat
			}
			for m := range entries(table[32:], uint32(le.Uint16(table[10:]))) {
				if !bytes.Equal(m[:16], parentLocator) {
					continue
				}
				size := le.Uint32(m[20:])
				if size > 1<<20 {
					return nil, errFormat
				}
				item, err := read(int64(region.off)+int64(le.Uint32(m[16:])), int64(size))
				if err != nil {
					return nil, err
				}
				named, err := locatorPaths(item)
				if err != nil {
					return nil, err
				}
				parents = append(parents, named...)
			}
		}
	}
	if len(metadata) == 0 {
		return nil, errFormat
	}
	// Opening a disk whose VM lost its power writes the log's entries to the
	// file first: what was read above must not be among them.
	metadata = append(metadata, span{0, headerArea})
	for _, off := range headers {
		h, err := read(off, 4<<10)
		if err != nil {
			return nil, err
		}
		guid := h[48:64]
		if string(h[:4]) != "head" || bytes.Equal(guid, make([]byte, 16)) {
			continue
		}
		size := le.Uint32(h[68:])
		if size == 0 || size > maxLog || size%(4<<10) != 0 {
			return nil, errFormat
		}
		log, err := read(int64(le.Uint64(h[72:])), int64(size))
		if err != nil {
			return nil, err
		}
		if err := logSpares(log, guid, metadata); err != nil {
			return nil, err
		}
	}
	return parents, nil
}

type span struct{ off, size uint64 }

func (s span) overlaps(o span) bool {
	return s.off < o.off+o.size && o.off < s.off+s.size
}

// entries yields the 32-byte entries of a table, at most n.
func entries(b []byte, n uint32) iter.Seq[[]byte] {
	return func(yield func([]byte) bool) {
		for ; n > 0 && len(b) >= 32; n, b = n-1, b[32:] {
			if !yield(b[:32]) {
				return
			}
		}
	}
}

// maxDescriptors is more than a log of maxLog has room for: each entry has its
// own sectors, and 126 or 128 descriptors to one.
const maxDescriptors = maxLog / 32

// logSpares fails if an entry of the log for the header's guid, valid or not,
// writes to any of areas. The log is a ring: an entry may run past its end.
func logSpares(log, guid []byte, areas []span) error {
	ring := slices.Concat(log, log)
	var total uint32
	for at := 0; at < len(log); at += 4 << 10 {
		e := ring[at : at+len(log)]
		if string(e[:4]) != "loge" || !bytes.Equal(e[32:48], guid) {
			continue
		}
		size, n := le.Uint32(e[8:]), le.Uint32(e[24:])
		if uint64(size) > uint64(len(log)) || 64+32*uint64(n) > uint64(size) {
			continue // not an entry Windows takes
		}
		if total += n; total > maxDescriptors {
			return errors.New("its log is not one Windows wrote")
		}
		for d := range entries(e[64:], n) {
			w := span{le.Uint64(d[16:]), 4 << 10}
			switch string(d[:4]) {
			case "desc":
			case "zero":
				w.size = le.Uint64(d[8:])
			default:
				continue
			}
			if w.off+w.size < w.off || slices.ContainsFunc(areas, w.overlaps) {
				return errors.New("its log would change where it says its parent disk is")
			}
		}
	}
	return nil
}

// locatorPaths returns the paths in a parent locator, its other keys being
// the identity of the parent.
func locatorPaths(item []byte) ([]string, error) {
	if len(item) < 20 {
		return nil, errFormat
	}
	text := func(off uint32, size uint16) (string, error) {
		if uint64(off)+uint64(size) > uint64(len(item)) {
			return "", errFormat
		}
		var u []uint16
		for b := item[off : off+uint32(size)]; len(b) >= 2; b = b[2:] {
			u = append(u, le.Uint16(b))
		}
		return string(utf16.Decode(u)), nil
	}
	var paths []string
	for i := range int(le.Uint16(item[18:])) {
		if len(item) < 20+12*(i+1) {
			return nil, errFormat
		}
		e := item[20+12*i:]
		key, err := text(le.Uint32(e), le.Uint16(e[8:]))
		if err != nil {
			return nil, err
		}
		value, err := text(le.Uint32(e[4:]), le.Uint16(e[10:]))
		if err != nil {
			return nil, err
		}
		if !strings.HasPrefix(key, "parent_linkage") {
			paths = append(paths, value)
		}
	}
	if len(paths) == 0 {
		return nil, errors.New("it names no parent disk")
	}
	return paths, nil
}
