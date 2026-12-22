package origin

import (
	"io"
	"time"
)

// IdleBody wraps a response body so a stalled stream is cancelled after idle
// without reading the body into memory.
func IdleBody(body io.ReadCloser, idle time.Duration, cancel func()) io.ReadCloser {
	wrapped := &idleBody{body: body, idle: idle, cancel: cancel}
	wrapped.timer = time.AfterFunc(idle, cancel)
	return wrapped
}

type idleBody struct {
	body   io.ReadCloser
	idle   time.Duration
	timer  *time.Timer
	cancel func()
}

func (b *idleBody) Read(p []byte) (int, error) {
	b.timer.Reset(b.idle)
	return b.body.Read(p)
}

func (b *idleBody) Close() error {
	b.timer.Stop()
	err := b.body.Close()
	b.cancel()
	return err
}
