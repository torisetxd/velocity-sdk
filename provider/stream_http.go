package provider

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"time"
)

const streamIdleTimeout = 5 * time.Minute

// Only count time spent waiting for the network. The consumer may be busy
// executing a tool or waiting for approval between reads.
func doStreamRequest(client *http.Client, req *http.Request) (*http.Response, error) {
	ctx, cancel := context.WithCancelCause(req.Context())
	idle := &ServerError{
		StatusCode: http.StatusGatewayTimeout,
		Message:    fmt.Sprintf("model stream idle for %s", streamIdleTimeout),
	}
	timer := time.AfterFunc(streamIdleTimeout, func() { cancel(idle) })
	resp, err := client.Do(req.WithContext(ctx))
	timer.Stop()
	if err != nil {
		cancel(nil)
		if context.Cause(ctx) == idle {
			return nil, idle
		}
		return nil, err
	}
	resp.Body = &streamBody{ReadCloser: resp.Body, ctx: ctx, cancel: cancel, timer: timer, idle: idle}
	return resp, nil
}

type streamBody struct {
	io.ReadCloser
	ctx    context.Context
	cancel context.CancelCauseFunc
	timer  *time.Timer
	idle   *ServerError
}

func (b *streamBody) Read(buf []byte) (int, error) {
	b.timer.Reset(streamIdleTimeout)
	n, err := b.ReadCloser.Read(buf)
	b.timer.Stop()
	if err != nil && context.Cause(b.ctx) == b.idle {
		return n, b.idle
	}
	return n, err
}

func (b *streamBody) Close() error {
	b.cancel(nil)
	return b.ReadCloser.Close()
}
