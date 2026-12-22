package proxy

import (
	"io"
	"net/http"
	"time"
)

// StreamIdleTimeout bounds how long one read of a streamed body may block. It
// is an idle bound: a long upload that keeps making progress is never cut, and
// the client's total size is never the limit.
const StreamIdleTimeout = 5 * time.Minute

// InboundBody wraps a client request body so every read carries a connection
// read deadline. A stalled client times out instead of holding a handler
// goroutine forever.
func InboundBody(w http.ResponseWriter, r *http.Request, idle time.Duration) io.ReadCloser {
	return &inboundBody{body: r.Body, controller: http.NewResponseController(w), idle: idle}
}

type inboundBody struct {
	body       io.ReadCloser
	controller *http.ResponseController
	idle       time.Duration
}

func (b *inboundBody) Read(p []byte) (int, error) {
	_ = b.controller.SetReadDeadline(time.Now().Add(b.idle))
	return b.body.Read(p)
}

func (b *inboundBody) Close() error { return b.body.Close() }
