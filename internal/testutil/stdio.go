// JSON-RPC tests use real stdio framing so stream cancellation, notifications
// and large messages exercise the same entry point as external clients.
package testutil

import (
	"bufio"
	"context"
	"encoding/json"
	"io"
	"testing"
	"time"
)

type StdioServer func(context.Context, io.Reader, io.Writer) error

type RPCPeer[R any] struct {
	T       *testing.T
	Input   *io.PipeWriter
	output  *bufio.Reader
	cancel  context.CancelFunc
	done    chan struct{}
	timeout time.Duration
}

func StartRPC[R any](t *testing.T, serve StdioServer, timeout time.Duration) *RPCPeer[R] {
	t.Helper()
	in, input := io.Pipe()
	output, out := io.Pipe()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		defer out.Close()
		_ = serve(ctx, in, out)
	}()
	return &RPCPeer[R]{T: t, Input: input, output: bufio.NewReader(output), cancel: cancel, done: done, timeout: timeout}
}

func (p *RPCPeer[R]) Close() {
	p.T.Helper()
	_ = p.Input.Close()
	p.cancel()
	select {
	case <-p.done:
	case <-time.After(p.timeout):
		p.T.Errorf("stdio server did not shut down within %s", p.timeout)
	}
}

func (p *RPCPeer[R]) Send(v any) {
	p.T.Helper()
	NoError(p.T, json.NewEncoder(p.Input).Encode(v), "write JSON-RPC request")
}

func (p *RPCPeer[R]) Receive() R {
	p.T.Helper()
	line, err := p.output.ReadBytes('\n')
	NoError(p.T, err, "read JSON-RPC response")
	var resp R
	if err := json.Unmarshal(line, &resp); err != nil {
		p.T.Fatalf("unmarshal JSON-RPC response %q: %v", line, err)
	}
	return resp
}
