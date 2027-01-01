package egress

import (
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/akunzai/glov/windows/internal/peer"
	"github.com/akunzai/glov/windows/internal/recordlog"
)

// Decisions.
const (
	Allow = "allow"
	// Deny is refused by the policy.
	Deny = "deny"
	// Fail is allowed, but unreachable.
	Fail = "fail"
)

// Record is one connection through the proxy: metadata only, never a body
// or a header value. Its JSON is the macOS daemon's.
type Record struct {
	// Time is an RFC 3339 UTC time, to the second.
	Time     string `json:"time"`
	VM       string `json:"vm"`
	Decision string `json:"decision"`
	// Host and Port are nil for a request too malformed to name one.
	Host *string `json:"host,omitempty"`
	Port *int    `json:"port,omitempty"`
	// BytesIn and BytesOut are the bytes to the guest and from it.
	BytesIn  int64  `json:"in"`
	BytesOut int64  `json:"out"`
	Reason   string `json:"reason,omitempty"`
	// Method, Path (without the query) and Status describe a request the
	// proxy read inside TLS; Secrets names the secrets it put in, never a
	// value.
	Method  string   `json:"method,omitempty"`
	Path    string   `json:"path,omitempty"`
	Status  int      `json:"status,omitzero"`
	Secrets []string `json:"secrets,omitempty"`
}

// NewRecord is a record made now; host "" names no target.
func NewRecord(vm, decision, host string, port int, reason string) Record {
	r := Record{Time: time.Now().UTC().Format(time.RFC3339), VM: vm, Decision: decision, Reason: reason}
	if host != "" {
		r.Host, r.Port = &host, &port
	}
	return r
}

// Target is host:port, [v6]:port, or "-".
func (r Record) Target() string {
	if r.Host == nil || r.Port == nil {
		return "-"
	}
	return target(*r.Host, *r.Port)
}

func target(host string, port int) string {
	if strings.Contains(host, ":") {
		return "[" + host + "]:" + strconv.Itoa(port)
	}
	return host + ":" + strconv.Itoa(port)
}

// Summary is "<decision> <target>[ <method> <path>][ <status>]
// in=<bytes> out=<bytes>[ secrets=<a,b>][ (<reason>)]".
func (r Record) Summary() string {
	s := r.Decision + " " + r.Target()
	if r.Method != "" && r.Path != "" {
		s += " " + r.Method + " " + r.Path
	}
	if r.Status != 0 {
		s += " " + strconv.Itoa(r.Status)
	}
	s += fmt.Sprintf(" in=%d out=%d", r.BytesIn, r.BytesOut)
	if len(r.Secrets) > 0 {
		s += " secrets=" + strings.Join(r.Secrets, ",")
	}
	if r.Reason != "" {
		s += " (" + r.Reason + ")"
	}
	return peer.Printable(s) // the guest chose the path, and names in the reason
}

// LogFile is the records' file in the VM's directory; past LogCap it is
// renamed to LogFile+".1", replacing that.
const (
	LogFile = "egress.log"
	LogCap  = 1 << 20
)

// Append adds r to the log at path, rotating it past limit bytes. A failure
// to write is dropped: glovd's log has the same line.
func Append(path string, limit int64, r Record) { recordlog.Append(path, limit, r) }

// Page is what Read returns; pass Cursor back to read only what comes after.
type Page = recordlog.Page[Record]

// Read returns the records after cursor (all of them), or without one the
// last limit; denied keeps deny and fail.
func Read(path, cursor string, denied bool, limit int) Page {
	var keep func(Record) bool
	if denied {
		keep = func(r Record) bool { return r.Decision != Allow }
	}
	return recordlog.Read(path, cursor, limit, keep)
}
