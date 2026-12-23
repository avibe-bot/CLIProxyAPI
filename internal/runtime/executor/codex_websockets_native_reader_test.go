package executor

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	native "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
)

// Keep the physical peer under test control. No sleeps: the old reader must
// finish deciding the injected frame before a new create can be claimed.
func nativeTestWire(t *testing.T) (client, peer *websocket.Conn) {
	t.Helper()
	accepted := make(chan *websocket.Conn, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c, err := (&websocket.Upgrader{}).Upgrade(w, r, nil)
		if err == nil {
			accepted <- c
		}
	}))
	t.Cleanup(srv.Close)
	c, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(srv.URL, "http"), nil)
	if err != nil {
		t.Fatal(err)
	}
	p := <-accepted
	t.Cleanup(func() { _ = c.Close(); _ = p.Close() })
	return c, p
}
func nativeQueued(t *testing.T, ch chan codexWebsocketRead) codexWebsocketRead {
	t.Helper()
	select {
	case ev := <-ch:
		return ev
	case <-time.After(3 * time.Second):
		t.Fatal("reader did not deliver")
		return codexWebsocketRead{}
	}
}
func TestNativePhysicalReaderBoundary(t *testing.T) {
	for _, mode := range []string{"idle-tail", "old-reader"} {
		t.Run(mode, func(t *testing.T) {
			conn, peer := nativeTestWire(t)
			r := &nativeProviderReader{conn: conn}
			s := &codexWebsocketSession{conn: conn, readerConn: conn, nativeReader: r}
			e := &CodexWebsocketsExecutor{}
			install := func(conn *websocket.Conn, prior *native.NativeTurn, parent string) (*native.NativeTurn, chan codexWebsocketRead) {
				t.Helper()
				n := native.NewNativeTurn("idx", parent, "event", prior)
				n.ProviderScoped = true
				b := []byte(`{"type":"response.create","event_id":"event"}`)
				p, ok := n.ProviderCreate(b)
				if !ok {
					t.Fatal("projection")
				}
				ch := s.activate(conn)
				if !s.claimNative(conn, ch, n, func() bool { return n.Claim(conn, "auth", "idx", "m", "acct", 1, 1, p) }) {
					t.Fatal("claim")
				}
				return n, ch
			}
			n, ch := install(conn, nil, "")
			stop := make(chan struct{})
			go func() { e.readNativeProvider(s, r); close(stop) }()
			send := func(p *websocket.Conn, b string) {
				t.Helper()
				if err := p.WriteMessage(websocket.TextMessage, []byte(b)); err != nil {
					t.Fatal(err)
				}
			}
			send(peer, `{"type":"response.created","response":{"id":"one"}}`)
			if nativeQueued(t, ch).err != nil {
				t.Fatal("first created rejected")
			}
			if mode == "idle-tail" {
				send(peer, `{"type":"response.completed","response":{"id":"one","status":"completed"}}`)
				if nativeQueued(t, ch).err != nil {
					t.Fatal("terminal rejected")
				}
				_, _, term, _ := n.Result()
				if term != "one" {
					t.Fatal("missing terminal")
				}
				s.clearActive(conn, ch)
				send(peer, `{"type":"response.output_text.delta","delta":"late"}`)
				select {
				case <-stop:
				case <-time.After(3 * time.Second):
					t.Fatal("idle tail ignored")
				}
				next := native.NewNativeTurn("idx", "one", "next", n)
				nc := s.activate(conn)
				if s.claimNative(conn, nc, next, func() bool { t.Fatal("late parent reached write"); return true }) || n.ProviderHandoff(next) {
					t.Fatal("parent reusable")
				}
				return
			}
			other, p2 := nativeTestWire(t)
			r2 := &nativeProviderReader{conn: other}
			s.connMu.Lock()
			s.conn, s.readerConn, s.nativeReader = other, other, r2
			s.connMu.Unlock()
			_, ch2 := install(other, nil, "")
			done2 := make(chan struct{})
			go func() { e.readNativeProvider(s, r2); close(done2) }()
			defer func() {
				_ = other.Close()
				select {
				case <-done2:
				case <-time.After(3 * time.Second):
					t.Error("replacement reader stuck")
				}
			}()
			send(peer, `{"type":"response.output_text.delta","delta":"stale"}`)
			select {
			case <-stop:
			case <-time.After(3 * time.Second):
				t.Fatal("obsolete reader survived")
			}
			send(p2, `{"type":"response.created","response":{"id":"two"}}`)
			ev := nativeQueued(t, ch2)
			if ev.conn != other || ev.err != nil || !strings.Contains(string(ev.payload), `"two"`) {
				t.Fatal("wrong reader reached successor")
			}
		})
	}
}
