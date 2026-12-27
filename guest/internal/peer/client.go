// Package peer is glov-peer: how a program in an isolated Linux VM uses the
// Windows VM its owner allowed (docs/guest-protocol.md "Peer VMs"). It runs as
// the user who calls it, so it reads and writes only what that user may; glovd
// decides everything else, on the host.
package peer

import (
	"bytes"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"

	"github.com/akunzai/glov/guest/internal/mirror"
	"github.com/akunzai/glov/guest/proto"
)

// HostPort is the host's vsock port for peer connections.
const HostPort = 4026

// session is one connection to glovd, which carries one operation.
type session struct {
	rwc io.ReadWriteCloser
	id  int
}

type message struct {
	ID     jsontext.Value `json:"id"`
	Method string         `json:"method"`
	Params jsontext.Value `json:"params"`
	Result jsontext.Value `json:"result"`
	Error  *proto.Error   `json:"error"`
}

func (s *session) read() (message, error) {
	var m message
	body, err := proto.ReadFrame(s.rwc)
	if err != nil {
		return m, fmt.Errorf("the connection to glovd on the host ended (did glovd restart, was the grant removed, a VM stopped, or its Guest Service updated?): %w", err)
	}
	return m, json.Unmarshal(body, &m)
}

// call sends a request and waits for its answer, decoded into result unless
// that is nil.
func (s *session) call(method string, params, result any) error {
	s.id++
	body, err := json.Marshal(struct {
		JSONRPC string `json:"jsonrpc"`
		ID      int    `json:"id"`
		Method  string `json:"method"`
		Params  any    `json:"params"`
	}{"2.0", s.id, method, params})
	if err != nil {
		return err
	}
	// A refused write is not the reason: glovd may have answered and closed.
	werr := proto.WriteFrame(s.rwc, body)
	m, err := s.read()
	if err != nil {
		return errors.Join(err, werr)
	}
	if m.Error != nil {
		return m.Error
	}
	if string(bytes.TrimSpace(m.ID)) != fmt.Sprint(s.id) {
		return errors.New("glovd answered another request")
	}
	if result == nil {
		return nil
	}
	return json.Unmarshal(m.Result, result)
}

type target struct {
	VM      string `json:"vm"`
	Project string `json:"project"`
}

// What a listing may hold, since the other VM may make one up without end.
const (
	maxEntries = 1_000_000
	maxPaths   = 256 << 20
)

// manifest lists the project's folder below subdir on the other VM. Hash is
// empty for a file the last sync did not write as it is now.
func (s *session) manifest(subdir string) ([]mirror.Entry, error) {
	var all []mirror.Entry
	size := 0
	for {
		var page struct {
			Entries []mirror.Entry `json:"entries"`
			Total   int            `json:"total"`
		}
		params := struct {
			Subdir string `json:"subdir"`
			Offset int    `json:"offset"`
		}{subdir, len(all)}
		if err := s.call("sync.manifest", params, &page); err != nil {
			return nil, err
		}
		all = append(all, page.Entries...)
		for _, e := range page.Entries {
			size += len(e.Path)
		}
		if len(all) > maxEntries || size > maxPaths {
			return nil, errors.New("the other VM lists too many files")
		}
		if len(all) >= page.Total || len(page.Entries) == 0 {
			return all, nil
		}
	}
}
