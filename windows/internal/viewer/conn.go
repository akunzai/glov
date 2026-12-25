package viewer

import (
	"context"
	"errors"
	"strconv"
	"sync"

	"github.com/akunzai/glov/windows/internal/rpc"
)

// Conn is how a Viewer reaches the glovd that has the VM.
type Conn interface {
	// Call calls a method of glovd's, connecting first where there is no
	// connection, and returns the ID of the connection it was made on. With a
	// connection in on, it is made on that one or not at all: the call fails
	// with ErrStale once another has taken its place. If ctx ends before the
	// answer of such a call, the connection is closed, so that glovd gives up
	// what waits there rather than do it later.
	Call(ctx context.Context, on, method string, params, result any) (id string, err error)
}

// ErrStale reports input for a connection that is gone. It was not sent.
var ErrStale = errors.New("the connection this input was made on has ended")

// Client is one connection to a glovd: an *rpc.Client or a *relay.Conn.
type Client interface {
	Call(ctx context.Context, method string, params, result any) error
	// Err is why the connection ended, or nil while it is up.
	Err() error
	Close() error
}

// Redialer is a Conn over one connection at a time, made anew once it ended.
type Redialer struct {
	// Dial connects to glovd.
	Dial func(context.Context) (Client, error)

	mu     sync.Mutex // held while connecting
	client Client
	made   int
}

// Call implements Conn.
func (r *Redialer) Call(ctx context.Context, on, method string, params, result any) (string, error) {
	c, id, err := r.connection(ctx, on)
	if err != nil {
		return "", err
	}
	err = c.Call(ctx, method, params, result)
	if on != "" && ctx.Err() != nil {
		c.Close()
	}
	if errors.Is(err, rpc.ErrClosed) {
		err = errors.New("the connection to glovd ended")
	}
	return id, err
}

func (r *Redialer) connection(ctx context.Context, on string) (Client, string, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	up := r.client != nil && r.client.Err() == nil
	if on != "" && (!up || on != strconv.Itoa(r.made)) {
		return nil, "", ErrStale
	}
	if !up {
		c, err := r.Dial(ctx)
		if err != nil {
			return nil, "", err
		}
		r.client = c
		r.made++
	}
	return r.client, strconv.Itoa(r.made), nil
}

// Close ends the connection.
func (r *Redialer) Close() {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.client != nil {
		r.client.Close()
	}
}
