/*
FILE: futures/stream_reconnect_test.go

DESCRIPTION:
Tests of StreamClient.OnUserStreamReconnect: the venue does not replay
user-data events missed while the socket was down, so a consumer needs to
know about every (re)connect of the user-data socket to re-seed over REST.

  - a callback registered before the stream starts receives the first
    connect;
  - a callback registered while the socket is up fires from the next
    reconnect on;
  - a socket dropped by the server and a listenKeyExpired frame both redial
    and fire every callback, before the first frame of the new socket is
    dispatched;
  - remove (idempotent) stops the callback, the others keep firing.

The mock serves the listenKey REST endpoint and the raw user-data endpoint
(/ws/<listenKey>); every socket pushes ORDER_TRADE_UPDATE frames whose client
order id carries the socket number ("s1", "s2", …), so a handler can tell
which socket a frame came from.
*/

package futures_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"

	aster "github.com/tonymontanov/go-aster"
	"github.com/tonymontanov/go-aster/futures"
	"github.com/tonymontanov/go-aster/futures/types"
)

// reconnectServer — mock of the listenKey endpoint and the user-data socket
// with server-side controls: drop the live socket, send listenKeyExpired.
type reconnectServer struct {
	srv      *httptest.Server
	upgrader websocket.Upgrader

	userSockets atomic.Int64
	expire      chan struct{}

	mu   sync.Mutex
	live []*websocket.Conn
}

func newReconnectServer(t *testing.T) *reconnectServer {
	var s *reconnectServer = &reconnectServer{expire: make(chan struct{}, 1)}
	s.srv = httptest.NewServer(http.HandlerFunc(s.handle))
	t.Cleanup(s.srv.Close)
	return s
}

func (s *reconnectServer) handle(w http.ResponseWriter, r *http.Request) {
	switch {
	case r.URL.Path == "/fapi/v3/listenKey":
		_, _ = w.Write([]byte(`{"listenKey":"lk1"}`))
	case strings.HasPrefix(r.URL.Path, "/ws/"):
		s.serveUser(w, r)
	default:
		w.WriteHeader(http.StatusNotFound)
	}
}

// dropUserSockets closes every live user-data socket from the server side.
func (s *reconnectServer) dropUserSockets() {
	s.mu.Lock()
	defer s.mu.Unlock()
	var i int
	for i = 0; i < len(s.live); i++ {
		_ = s.live[i].Close()
	}
	s.live = nil
}

// expireListenKey makes the live socket send a listenKeyExpired frame.
func (s *reconnectServer) expireListenKey() {
	s.expire <- struct{}{}
}

// serveUser pushes ORDER_TRADE_UPDATE frames tagged with the socket number.
func (s *reconnectServer) serveUser(w http.ResponseWriter, r *http.Request) {
	var conn *websocket.Conn
	var err error
	conn, err = s.upgrader.Upgrade(w, r, nil)
	if err != nil {
		return
	}
	defer conn.Close()
	var number int64 = s.userSockets.Add(1)
	s.mu.Lock()
	s.live = append(s.live, conn)
	s.mu.Unlock()

	var done chan struct{} = make(chan struct{})
	go func() {
		defer close(done)
		for {
			if _, _, readErr := conn.ReadMessage(); readErr != nil {
				return
			}
		}
	}()
	var frame []byte = []byte(`{"e":"ORDER_TRADE_UPDATE","E":1,"T":1,"o":{"s":"BTCUSDT","c":"s` +
		strconv.FormatInt(number, 10) + `","S":"BUY","o":"LIMIT","X":"NEW","i":1,"q":"1","p":"1"}}`)
	var ticker *time.Ticker = time.NewTicker(pushPeriod)
	defer ticker.Stop()
	for {
		select {
		case <-done:
			return
		case <-s.expire:
			if conn.WriteMessage(websocket.TextMessage, []byte(`{"e":"listenKeyExpired","E":1}`)) != nil {
				return
			}
		case <-ticker.C:
			if conn.WriteMessage(websocket.TextMessage, frame) != nil {
				return
			}
		}
	}
}

// newReconnectClient builds a futures client over the mock.
func newReconnectClient(t *testing.T, s *reconnectServer) *futures.Client {
	t.Helper()
	var client *aster.Client
	var err error
	client, err = aster.NewClient(aster.Config{
		User:       testUser,
		PrivateKey: testPrivateKey,
		REST:       aster.RestConfig{FuturesBaseURL: s.srv.URL},
		WS: aster.WsConfig{
			FuturesURL:              "ws" + strings.TrimPrefix(s.srv.URL, "http"),
			ReconnectInitialBackoff: 10 * time.Millisecond,
			ReconnectMaxBackoff:     50 * time.Millisecond,
		},
	})
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	t.Cleanup(func() { _ = client.Close() })
	var f *futures.Client
	var ok bool
	f, ok = client.Futures().(*futures.Client)
	if !ok || f == nil {
		t.Fatal("Futures() did not return *futures.Client")
	}
	return f
}

func TestStream_OnUserStreamReconnect(t *testing.T) {
	var server *reconnectServer = newReconnectServer(t)
	var f *futures.Client = newReconnectClient(t, server)

	// Registered before the user-data stream exists: receives the first
	// connect too.
	var early, late atomic.Int64
	var removeEarly func() = f.Stream().OnUserStreamReconnect(func() { early.Add(1) })
	if remove := f.Stream().OnUserStreamReconnect(nil); remove == nil {
		t.Fatal("OnUserStreamReconnect(nil) returned a nil remove func")
	} else {
		remove()
	}

	// A frame of socket N must find the connect callback fired at least N
	// times: the callback runs before the first frame of the socket.
	var connects atomic.Int64
	f.Stream().OnUserStreamReconnect(func() { connects.Add(1) })
	var lastSocket, frames, earlyFrames atomic.Int64
	var handler func(types.OrderUpdate) = func(upd types.OrderUpdate) {
		var number int64
		var err error
		number, err = strconv.ParseInt(strings.TrimPrefix(upd.ClientOrderID, "s"), 10, 64)
		if err != nil {
			t.Errorf("unexpected client order id %q", upd.ClientOrderID)
			return
		}
		if connects.Load() < number {
			earlyFrames.Add(1)
		}
		lastSocket.Store(number)
		frames.Add(1)
	}
	if err := f.Stream().WatchOrderUpdates(context.Background(), handler, nil); err != nil {
		t.Fatalf("WatchOrderUpdates: %v", err)
	}
	waitCount(t, "first connect callbacks", &early, 1)
	waitCount(t, "frames of the first socket", &frames, 1)

	// Registered while the socket is up: no call for the live socket.
	var removeLate func() = f.Stream().OnUserStreamReconnect(func() { late.Add(1) })
	stillReceiving(t, "frames after a late registration", &frames)
	if late.Load() != 0 {
		t.Fatalf("late callback fired %d times without a reconnect", late.Load())
	}

	// The server drops the socket: the SDK redials and fires both callbacks.
	server.dropUserSockets()
	waitCount(t, "early callback after a dropped socket", &early, 2)
	waitCount(t, "late callback after a dropped socket", &late, 1)
	waitCount(t, "frames of the second socket", &lastSocket, 2)

	// listenKeyExpired: the SDK bounces the socket, the redial fires again.
	server.expireListenKey()
	waitCount(t, "early callback after listenKeyExpired", &early, 3)
	waitCount(t, "late callback after listenKeyExpired", &late, 2)
	waitCount(t, "frames of the third socket", &lastSocket, 3)

	// remove stops one callback; the other keeps firing.
	removeEarly()
	removeEarly()
	server.dropUserSockets()
	waitCount(t, "late callback after remove of the early one", &late, 3)
	waitCount(t, "frames of the fourth socket", &lastSocket, 4)
	if n := early.Load(); n != 3 {
		t.Fatalf("removed callback fired: %d calls, want 3", n)
	}
	removeLate()

	if n := earlyFrames.Load(); n != 0 {
		t.Fatalf("%d frames were dispatched before the connect callback of their socket", n)
	}
	if n := server.userSockets.Load(); n != 4 {
		t.Fatalf("user-data sockets opened: %d, want 4", n)
	}
}
