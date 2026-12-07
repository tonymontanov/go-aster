/*
FILE: futures/stream_lifetime_test.go

DESCRIPTION:
Regression tests of the stream lifetime (audit 06.12.2026, Z10-01): both WS
connections of the profile were started on the ctx of the FIRST Watch* call,
so cancelling it closed the socket under every other subscriber and a later
Watch* returned nil without ever receiving a frame. Now:

  - market: cancelling the first caller's ctx removes only its stream
    (UNSUBSCRIBE on the wire); the other subscription keeps receiving and a
    new Watch* receives too, all on the one socket;
  - user data: cancelling the first caller's ctx removes only its handler;
    the other handler keeps receiving, a new Watch* receives too, the
    listenKey keepalive keeps running, the socket and the listenKey stay;
  - aster.Client.Close stops both connections and the keepalive loop, and a
    Watch* after Close fails.

The mock serves the listenKey REST endpoint, the combined market endpoint
(/stream: SUBSCRIBE / UNSUBSCRIBE, a frame for every subscribed stream every
10 ms) and the raw user-data endpoint (/ws/<listenKey>: ORDER_TRADE_UPDATE and
ACCOUNT_UPDATE every 10 ms).
*/

package futures_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"

	aster "github.com/tonymontanov/go-aster"
	"github.com/tonymontanov/go-aster/futures"
	"github.com/tonymontanov/go-aster/futures/types"
	"github.com/tonymontanov/go-aster/internal/codec"
)

// lifetimeWait — how long to wait for an asynchronous effect.
const lifetimeWait time.Duration = 3 * time.Second

// pushPeriod — cadence of the mock's push frames.
const pushPeriod time.Duration = 10 * time.Millisecond

// lifetimeServer — mock of the Aster futures REST + WS endpoints.
type lifetimeServer struct {
	t        *testing.T
	srv      *httptest.Server
	upgrader websocket.Upgrader

	listenKeyPosts atomic.Int64
	listenKeyPuts  atomic.Int64
	marketSockets  atomic.Int64
	userSockets    atomic.Int64
	liveSockets    atomic.Int64

	mu     sync.Mutex
	unsubs []string
}

func newLifetimeServer(t *testing.T) *lifetimeServer {
	var s *lifetimeServer = &lifetimeServer{t: t}
	s.srv = httptest.NewServer(http.HandlerFunc(s.handle))
	t.Cleanup(s.srv.Close)
	return s
}

func (s *lifetimeServer) wsURL() string {
	return "ws" + strings.TrimPrefix(s.srv.URL, "http")
}

func (s *lifetimeServer) unsubscribed() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []string = make([]string, len(s.unsubs))
	copy(out, s.unsubs)
	return out
}

func (s *lifetimeServer) handle(w http.ResponseWriter, r *http.Request) {
	switch {
	case r.URL.Path == "/fapi/v3/listenKey" && r.Method == http.MethodPost:
		s.listenKeyPosts.Add(1)
		_, _ = w.Write([]byte(`{"listenKey":"lk1"}`))
	case r.URL.Path == "/fapi/v3/listenKey" && r.Method == http.MethodPut:
		s.listenKeyPuts.Add(1)
		_, _ = w.Write([]byte(`{}`))
	case r.URL.Path == "/stream":
		s.serveMarket(w, r)
	case strings.HasPrefix(r.URL.Path, "/ws/"):
		s.serveUser(w, r)
	default:
		w.WriteHeader(http.StatusNotFound)
	}
}

// serveMarket — combined endpoint: tracks SUBSCRIBE / UNSUBSCRIBE and pushes
// a bookTicker frame for every subscribed stream.
func (s *lifetimeServer) serveMarket(w http.ResponseWriter, r *http.Request) {
	var conn *websocket.Conn
	var err error
	conn, err = s.upgrader.Upgrade(w, r, nil)
	if err != nil {
		return
	}
	s.marketSockets.Add(1)
	s.liveSockets.Add(1)
	defer s.liveSockets.Add(-1)
	defer conn.Close()

	var subsMu sync.Mutex
	var subs map[string]bool = map[string]bool{}
	var writeMu sync.Mutex
	var done chan struct{} = make(chan struct{})
	defer close(done)
	go func() {
		var ticker *time.Ticker = time.NewTicker(pushPeriod)
		defer ticker.Stop()
		for {
			select {
			case <-done:
				return
			case <-ticker.C:
			}
			subsMu.Lock()
			var streams []string = make([]string, 0, len(subs))
			var name string
			for name = range subs {
				streams = append(streams, name)
			}
			subsMu.Unlock()
			var i int
			for i = 0; i < len(streams); i++ {
				var frame string = `{"stream":"` + streams[i] + `","data":{"u":1,"E":1,"T":1,"s":"X","b":"1","B":"1","a":"2","A":"1"}}`
				writeMu.Lock()
				var writeErr error = conn.WriteMessage(websocket.TextMessage, []byte(frame))
				writeMu.Unlock()
				if writeErr != nil {
					return
				}
			}
		}
	}()

	for {
		var payload []byte
		_, payload, err = conn.ReadMessage()
		if err != nil {
			return
		}
		var op struct {
			Method string   `json:"method"`
			Params []string `json:"params"`
			ID     uint64   `json:"id"`
		}
		if codec.Unmarshal(payload, &op) != nil {
			continue
		}
		subsMu.Lock()
		var i int
		for i = 0; i < len(op.Params); i++ {
			switch op.Method {
			case "SUBSCRIBE":
				subs[op.Params[i]] = true
			case "UNSUBSCRIBE":
				delete(subs, op.Params[i])
				s.mu.Lock()
				s.unsubs = append(s.unsubs, op.Params[i])
				s.mu.Unlock()
			}
		}
		subsMu.Unlock()
	}
}

// serveUser — raw user-data endpoint: pushes ORDER_TRADE_UPDATE and
// ACCOUNT_UPDATE every pushPeriod.
func (s *lifetimeServer) serveUser(w http.ResponseWriter, r *http.Request) {
	var conn *websocket.Conn
	var err error
	conn, err = s.upgrader.Upgrade(w, r, nil)
	if err != nil {
		return
	}
	s.userSockets.Add(1)
	s.liveSockets.Add(1)
	defer s.liveSockets.Add(-1)
	defer conn.Close()

	var done chan struct{} = make(chan struct{})
	go func() {
		defer close(done)
		for {
			if _, _, readErr := conn.ReadMessage(); readErr != nil {
				return
			}
		}
	}()
	var ticker *time.Ticker = time.NewTicker(pushPeriod)
	defer ticker.Stop()
	var frames = []string{
		`{"e":"ORDER_TRADE_UPDATE","E":1,"T":1,"o":{"s":"BTCUSDT","c":"c1","S":"BUY","o":"LIMIT","X":"NEW","i":1,"q":"1","p":"1"}}`,
		`{"e":"ACCOUNT_UPDATE","E":1,"T":1,"a":{"m":"ORDER","B":[],"P":[{"s":"BTCUSDT","pa":"1","ep":"1","ps":"BOTH"}]}}`,
	}
	for {
		select {
		case <-done:
			return
		case <-ticker.C:
		}
		var i int
		for i = 0; i < len(frames); i++ {
			if conn.WriteMessage(websocket.TextMessage, []byte(frames[i])) != nil {
				return
			}
		}
	}
}

// newLifetimeClient builds a root client + futures client over the mock.
func newLifetimeClient(t *testing.T, s *lifetimeServer) (*aster.Client, *futures.Client) {
	t.Helper()
	var client *aster.Client
	var err error
	client, err = aster.NewClient(aster.Config{
		User:       testUser,
		PrivateKey: testPrivateKey,
		REST:       aster.RestConfig{FuturesBaseURL: s.srv.URL},
		WS: aster.WsConfig{
			FuturesURL:                 s.wsURL(),
			ReconnectInitialBackoff:    10 * time.Millisecond,
			ReconnectMaxBackoff:        50 * time.Millisecond,
			SubscribeInterval:          time.Millisecond,
			ListenKeyKeepaliveInterval: 20 * time.Millisecond,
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
	return client, f
}

func waitCount(t *testing.T, what string, counter *atomic.Int64, atLeast int64) {
	t.Helper()
	var deadline time.Time = time.Now().Add(lifetimeWait)
	for time.Now().Before(deadline) {
		if counter.Load() >= atLeast {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("%s: got %d frames, want at least %d", what, counter.Load(), atLeast)
}

// stillReceiving fails unless counter grows after the moment of the call.
func stillReceiving(t *testing.T, what string, counter *atomic.Int64) {
	t.Helper()
	waitCount(t, what, counter, counter.Load()+3)
}

func TestStream_FirstCallerCtxCancel_KeepsMarketConnection(t *testing.T) {
	var server *lifetimeServer = newLifetimeServer(t)
	var _, f = newLifetimeClient(t, server)

	var first, cancelFirst = context.WithCancel(context.Background())
	defer cancelFirst()
	var btc, eth, sol atomic.Int64
	if err := f.Stream().WatchSpread(first, "BTCUSDT", func(types.QuotedSpreadUpdate) { btc.Add(1) }, nil); err != nil {
		t.Fatalf("WatchSpread BTCUSDT: %v", err)
	}
	if err := f.Stream().WatchSpread(context.Background(), "ETHUSDT", func(types.QuotedSpreadUpdate) { eth.Add(1) }, nil); err != nil {
		t.Fatalf("WatchSpread ETHUSDT: %v", err)
	}
	waitCount(t, "BTCUSDT before cancel", &btc, 1)
	waitCount(t, "ETHUSDT before cancel", &eth, 1)

	// The first caller leaves (symbol switch / resubscribe in the core).
	cancelFirst()
	stillReceiving(t, "ETHUSDT after the first caller's ctx was cancelled", &eth)

	if err := f.Stream().WatchSpread(context.Background(), "SOLUSDT", func(types.QuotedSpreadUpdate) { sol.Add(1) }, nil); err != nil {
		t.Fatalf("WatchSpread SOLUSDT after cancel: %v", err)
	}
	waitCount(t, "SOLUSDT subscribed after the first caller's ctx was cancelled", &sol, 1)

	// The cancelled subscription itself is gone: UNSUBSCRIBE on the wire and
	// its handler is silent.
	var deadline time.Time = time.Now().Add(lifetimeWait)
	for !containsString(server.unsubscribed(), "btcusdt@bookTicker") {
		if time.Now().After(deadline) {
			t.Fatalf("no UNSUBSCRIBE for the cancelled stream; got %v", server.unsubscribed())
		}
		time.Sleep(5 * time.Millisecond)
	}
	var btcAfter int64 = btc.Load()
	time.Sleep(5 * pushPeriod)
	if btc.Load() != btcAfter {
		t.Fatalf("cancelled subscription still receives: %d → %d", btcAfter, btc.Load())
	}
	if containsString(server.unsubscribed(), "ethusdt@bookTicker") {
		t.Fatal("a foreign ctx unsubscribed ETHUSDT")
	}
	if n := server.marketSockets.Load(); n != 1 {
		t.Fatalf("market sockets opened: %d, want 1", n)
	}
}

func TestStream_FirstCallerCtxCancel_KeepsUserStream(t *testing.T) {
	var server *lifetimeServer = newLifetimeServer(t)
	var _, f = newLifetimeClient(t, server)

	var first, cancelFirst = context.WithCancel(context.Background())
	defer cancelFirst()
	var firstOrders, accounts, laterOrders atomic.Int64
	// The first call starts the user-data connection and the keepalive loop.
	if err := f.Stream().WatchOrderUpdates(first, func(types.OrderUpdate) { firstOrders.Add(1) }, nil); err != nil {
		t.Fatalf("WatchOrderUpdates: %v", err)
	}
	if err := f.Stream().WatchAccountUpdates(context.Background(), func(types.AccountUpdate) { accounts.Add(1) }, nil); err != nil {
		t.Fatalf("WatchAccountUpdates: %v", err)
	}
	waitCount(t, "orders before cancel", &firstOrders, 1)
	waitCount(t, "accounts before cancel", &accounts, 1)

	cancelFirst()
	stillReceiving(t, "accounts after the first caller's ctx was cancelled", &accounts)
	if err := f.Stream().WatchOrderUpdates(context.Background(), func(types.OrderUpdate) { laterOrders.Add(1) }, nil); err != nil {
		t.Fatalf("WatchOrderUpdates after cancel: %v", err)
	}
	waitCount(t, "orders subscribed after the first caller's ctx was cancelled", &laterOrders, 1)
	stillReceiving(t, "listenKey keepalive after the first caller's ctx was cancelled", &server.listenKeyPuts)

	// The cancelled caller's handler is removed.
	time.Sleep(2 * pushPeriod)
	var firstAfter int64 = firstOrders.Load()
	time.Sleep(5 * pushPeriod)
	if firstOrders.Load() != firstAfter {
		t.Fatalf("handler of the cancelled call still receives: %d → %d", firstAfter, firstOrders.Load())
	}
	if n := server.userSockets.Load(); n != 1 {
		t.Fatalf("user-data sockets opened: %d, want 1", n)
	}
	if n := server.listenKeyPosts.Load(); n != 1 {
		t.Fatalf("listenKeys created: %d, want 1", n)
	}
}

func TestStream_ClientClose_StopsConnections(t *testing.T) {
	var server *lifetimeServer = newLifetimeServer(t)
	var client, f = newLifetimeClient(t, server)

	var spreads, orders atomic.Int64
	if err := f.Stream().WatchSpread(context.Background(), "BTCUSDT", func(types.QuotedSpreadUpdate) { spreads.Add(1) }, nil); err != nil {
		t.Fatalf("WatchSpread: %v", err)
	}
	if err := f.Stream().WatchOrderUpdates(context.Background(), func(types.OrderUpdate) { orders.Add(1) }, nil); err != nil {
		t.Fatalf("WatchOrderUpdates: %v", err)
	}
	waitCount(t, "spreads", &spreads, 1)
	waitCount(t, "orders", &orders, 1)

	if err := client.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	var deadline time.Time = time.Now().Add(lifetimeWait)
	for server.liveSockets.Load() != 0 {
		if time.Now().After(deadline) {
			t.Fatalf("sockets still open after Close: %d", server.liveSockets.Load())
		}
		time.Sleep(5 * time.Millisecond)
	}
	var puts int64 = server.listenKeyPuts.Load()
	time.Sleep(5 * pushPeriod)
	if server.listenKeyPuts.Load() != puts {
		t.Fatal("listenKey keepalive still running after Close")
	}

	var errSeen atomic.Int64
	if err := f.Stream().WatchSpread(context.Background(), "ETHUSDT", func(types.QuotedSpreadUpdate) {}, func(error) { errSeen.Add(1) }); err == nil {
		t.Fatal("market Watch* after Close must fail")
	}
	if err := f.Stream().WatchAccountUpdates(context.Background(), func(types.AccountUpdate) {}, func(error) { errSeen.Add(1) }); err == nil {
		t.Fatal("user-data Watch* after Close must fail")
	}
	if errSeen.Load() != 2 {
		t.Fatalf("errHandler calls after Close: %d, want 2", errSeen.Load())
	}
	if server.marketSockets.Load() != 1 || server.userSockets.Load() != 1 {
		t.Fatalf("sockets redialled after Close: market %d, user %d", server.marketSockets.Load(), server.userSockets.Load())
	}
}

func containsString(list []string, want string) bool {
	var i int
	for i = 0; i < len(list); i++ {
		if list[i] == want {
			return true
		}
	}
	return false
}
