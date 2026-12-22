package origin

import (
	"io"
	"sync"
	"testing"
	"time"
)

// once returns a cancel function that may be called more than once, like the
// context.CancelFunc the transport passes in production.
func once(ch chan struct{}) func() {
	var o sync.Once
	return func() { o.Do(func() { close(ch) }) }
}

// blockingBody blocks in Read until released, like a stalled origin.
type blockingBody struct {
	release chan struct{}
	closed  bool
}

func (b *blockingBody) Read([]byte) (int, error) {
	<-b.release
	return 0, io.EOF
}

func (b *blockingBody) Close() error {
	b.closed = true
	return nil
}

func TestIdleBodyCancelsStalledRead(t *testing.T) {
	body := &blockingBody{release: make(chan struct{})}
	cancelled := make(chan struct{})
	idle := IdleBody(body, 20*time.Millisecond, once(cancelled))

	done := make(chan struct{})
	go func() {
		_, _ = io.ReadAll(idle)
		close(done)
	}()

	select {
	case <-cancelled:
	case <-time.After(2 * time.Second):
		t.Fatal("a stalled body was not cancelled by the read deadline")
	}
	close(body.release)
	<-done
	_ = idle.Close()
}

func TestIdleBodyCloseCancels(t *testing.T) {
	body := &blockingBody{release: make(chan struct{})}
	cancelled := make(chan struct{})
	idle := IdleBody(body, time.Hour, once(cancelled))
	if err := idle.Close(); err != nil {
		t.Fatal(err)
	}
	select {
	case <-cancelled:
	case <-time.After(time.Second):
		t.Fatal("closing the body did not release the request context")
	}
	if !body.closed {
		t.Error("underlying body was not closed")
	}
	close(body.release)
}
