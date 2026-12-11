/*
FILE: internal/ws/conn_lifetime_test.go

DESCRIPTION:
Tests of the connection lifetime rules: cancelling the ctx passed to the first
Start does not close the socket (a later subscription still reaches the wire
and receives frames), SubscribeContext removes only the subscription it
registered (never a newer one of the same stream, never another stream), and
Start after Close does not install a supervisor. The end-to-end regression
through the domain Watch* methods lives in futures/stream_lifetime_test.go.
*/

package ws

import (
	"context"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

// lifetimeWait — how long to wait for an asynchronous effect.
const lifetimeWait time.Duration = 3 * time.Second

func (c *Conn) registered(stream string) *Subscription {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.subs[stream]
}

func waitUntil(t *testing.T, what string, cond func() bool) {
	t.Helper()
	var deadline time.Time = time.Now().Add(lifetimeWait)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("timeout waiting for %s", what)
}

func TestConn_StartCtxCancel_KeepsSocket(t *testing.T) {
	var server *testWsServer = newTestWsServer(t)
	var conn *Conn = NewConn(testConfig(), func(context.Context) (string, error) { return server.url(), nil }, nil, nil)
	defer conn.Close()

	var first, cancelFirst = context.WithCancel(context.Background())
	conn.Start(first)
	var serverConn *websocket.Conn = server.waitConn(t)
	cancelFirst()
	time.Sleep(50 * time.Millisecond)

	var received atomic.Int64
	if err := conn.Subscribe(&Subscription{Stream: "ethusdt@bookTicker", Handler: func([]byte) { received.Add(1) }}); err != nil {
		t.Fatalf("Subscribe after the starter's ctx was cancelled: %v", err)
	}
	server.waitFrameContaining(t, "ethusdt@bookTicker")
	_ = serverConn.WriteMessage(websocket.TextMessage, []byte(`{"stream":"ethusdt@bookTicker","data":{"u":1}}`))
	waitUntil(t, "a frame on the socket started with a cancelled ctx", func() bool { return received.Load() > 0 })

	server.mu.Lock()
	var sockets int = len(server.conns)
	server.mu.Unlock()
	if sockets != 1 {
		t.Fatalf("sockets opened: %d, want 1 (the starter's ctx must not close the connection)", sockets)
	}
}

func TestConn_SubscribeContext_RemovesOnlyItsSubscription(t *testing.T) {
	var server *testWsServer = newTestWsServer(t)
	var conn *Conn = NewConn(testConfig(), func(context.Context) (string, error) { return server.url(), nil }, nil, nil)
	defer conn.Close()
	conn.Start(context.Background())
	_ = server.waitConn(t)

	var noop = func([]byte) {}
	var older *Subscription = &Subscription{Stream: "btcusdt@bookTicker", Handler: noop}
	var newer *Subscription = &Subscription{Stream: "btcusdt@bookTicker", Handler: noop}
	var other *Subscription = &Subscription{Stream: "ethusdt@bookTicker", Handler: noop}
	var ctxOld, cancelOld = context.WithCancel(context.Background())
	defer cancelOld()
	var ctxNew, cancelNew = context.WithCancel(context.Background())
	defer cancelNew()

	if err := conn.SubscribeContext(ctxOld, older); err != nil {
		t.Fatalf("SubscribeContext older: %v", err)
	}
	if err := conn.SubscribeContext(context.Background(), other); err != nil {
		t.Fatalf("SubscribeContext other: %v", err)
	}
	if err := conn.SubscribeContext(ctxNew, newer); err != nil {
		t.Fatalf("SubscribeContext newer: %v", err)
	}

	cancelOld()
	time.Sleep(50 * time.Millisecond)
	if conn.registered(older.Stream) != newer {
		t.Fatal("cancelling the older subscriber's ctx removed the newer subscription")
	}
	var frames []string = server.sentFrames()
	var i int
	for i = 0; i < len(frames); i++ {
		if strings.Contains(frames[i], "UNSUBSCRIBE") {
			t.Fatalf("UNSUBSCRIBE sent for a stream that a newer subscription still holds: %s", frames[i])
		}
	}

	cancelNew()
	waitUntil(t, "removal of the cancelled subscription", func() bool { return conn.registered(newer.Stream) == nil })
	server.waitFrameContaining(t, "UNSUBSCRIBE")
	if conn.registered(other.Stream) != other {
		t.Fatal("another stream was removed by a foreign ctx")
	}
}

func TestConn_StartAfterClose_IsNoop(t *testing.T) {
	var conn *Conn = NewConn(testConfig(), func(context.Context) (string, error) { return "ws://127.0.0.1:1", nil }, nil, nil)
	conn.Close()
	conn.Start(context.Background())
	conn.mu.RLock()
	var cancel context.CancelFunc = conn.cancel
	conn.mu.RUnlock()
	if cancel != nil {
		t.Fatal("Start after Close must not install a supervisor")
	}
	var err error = conn.SubscribeContext(context.Background(), &Subscription{Stream: "btcusdt@bookTicker", Handler: func([]byte) {}})
	if err != ErrConnClosed {
		t.Fatalf("SubscribeContext after Close: got %v, want ErrConnClosed", err)
	}
}

// A closed transport deterministically rejects the write without running a
// supervisor. A later reconnect uses the registry left by that failure.
func TestSubscribeContextWriteFailureRestoresRegistry(t *testing.T) {
	var server *testWsServer = newTestWsServer(t)
	var c *Conn = NewConn(testConfig(), func(context.Context) (string, error) { return server.url(), nil }, nil, nil)
	defer c.Close()
	var originalFrames atomic.Int64
	var original *Subscription = &Subscription{Stream: "existing", Handler: func([]byte) { originalFrames.Add(1) }}
	var owner context.Context
	var cancelOwner context.CancelFunc
	owner, cancelOwner = context.WithCancel(t.Context())
	defer cancelOwner()
	if err := c.SubscribeContext(owner, original); err != nil {
		t.Fatal(err)
	}
	var broken *websocket.Conn
	var err error
	broken, _, err = websocket.DefaultDialer.Dial(server.url(), nil)
	if err != nil {
		t.Fatal(err)
	}
	_ = server.waitConn(t)
	_ = broken.Close()
	c.socket = broken
	var failed context.Context
	var cancelFailed context.CancelFunc
	failed, cancelFailed = context.WithCancel(t.Context())
	defer cancelFailed()
	for _, stream := range []string{"existing", "fresh"} {
		if err = c.SubscribeContext(failed, &Subscription{Stream: stream, Handler: func([]byte) { t.Error("failed handler received a frame") }}); err == nil {
			t.Fatal("expected write error")
		}
	}
	cancelFailed()
	if c.registered("existing") != original || c.registered("fresh") != nil {
		t.Fatal("failed write changed the registry")
	}
	c.socket = nil
	c.Start(t.Context())
	var live *websocket.Conn = server.waitConn(t)
	server.waitFrameContaining(t, "existing")
	if err = live.WriteMessage(websocket.TextMessage, []byte(`{"stream":"existing","data":{}}`)); err != nil {
		t.Fatal(err)
	}
	waitUntil(t, "restored handler", func() bool { return originalFrames.Load() == 1 })
	cancelOwner()
	server.waitFrameContaining(t, "UNSUBSCRIBE")
	if c.registered("existing") != nil {
		t.Fatal("original owner could not detach")
	}
}
