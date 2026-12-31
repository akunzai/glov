package guestservice

import (
	"net"
	"strings"
	"testing"
	"time"

	"github.com/akunzai/glov/guest/proto"
)

// A notification that cannot be sent must not end the connection: sent again
// on the next one, it would end that too, and so on.
func TestANotificationThatCannotBeSentIsDropped(t *testing.T) {
	near, far := net.Pipe()
	defer near.Close()
	h := newHub()
	h.set(proto.NewConn(far))
	go func() {
		h.notify("x", "caf\xe9")
		h.notify("x", strings.Repeat("a", proto.MaxFrame))
		h.notify("x", "fine")
	}()
	near.SetReadDeadline(time.Now().Add(10 * time.Second))
	body, err := proto.ReadFrame(near)
	if err != nil || !strings.Contains(string(body), "fine") {
		t.Fatalf("%s, %v", body, err)
	}
}
