package exec

import (
	"bytes"
	"io"
	"sync"
	"time"

	"github.com/akunzai/glov/guest/proto"
)

// RunUser runs argv in the console user's session, as exec.start with
// as: "user" does, and returns its output once it exits. It kills the
// process when it outlives timeout.
func RunUser(argv []string, timeout time.Duration) (stdout, stderr []byte, code int, err error) {
	c, _, err := startUser(StartParams{Argv: argv})
	if err != nil {
		return nil, nil, 0, err
	}
	defer c.Close()
	var out, errOut bytes.Buffer
	var wg sync.WaitGroup
	wg.Add(2)
	go func() { defer wg.Done(); io.Copy(&out, c.Stdout()); c.Stdout().Close() }()
	go func() { defer wg.Done(); io.Copy(&errOut, c.Stderr()); c.Stderr().Close() }()
	done := make(chan int, 1)
	go func() { done <- c.Wait() }()
	select {
	case code = <-done:
	case <-time.After(timeout):
		c.Kill()
		<-done
		wg.Wait()
		return out.Bytes(), errOut.Bytes(), 0, proto.Errorf(proto.CodeOS, "%s did not finish within %s", argv[0], timeout)
	}
	wg.Wait()
	return out.Bytes(), errOut.Bytes(), code, nil
}
