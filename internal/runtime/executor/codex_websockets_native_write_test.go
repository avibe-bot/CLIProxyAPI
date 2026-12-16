package executor

import (
	"github.com/gorilla/websocket"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// A turn waiting on the socket writer must not keep a grant checked before the wait.
func TestNativeResponsesQueuedWriteRechecksGrant(t *testing.T) {
	received := make(chan bool, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		peer, e := (&websocket.Upgrader{}).Upgrade(w, r, nil)
		if e != nil {
			received <- false
			return
		}
		defer peer.Close()
		_, _, e = peer.ReadMessage()
		received <- e == nil
	}))
	defer server.Close()
	c, _, e := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(server.URL, "http"), nil)
	if e != nil {
		t.Fatal(e)
	}
	defer c.Close()
	s := &codexWebsocketSession{}
	s.writeMu.Lock()
	started := make(chan struct{})
	done := make(chan error, 1)
	isCurrent := true
	go func() {
		close(started)
		done <- s.writeMessageIf(c, websocket.TextMessage, []byte(`{}`), func() bool { return isCurrent })
	}()
	<-started
	isCurrent = false
	s.writeMu.Unlock()
	if e := <-done; e == nil {
		t.Fatal("revoked queued write was not refused")
	}
	_ = c.Close()
	select {
	case wrote := <-received:
		if wrote {
			t.Fatal("unexpected model frame")
		}
	case <-time.After(3 * time.Second):
		t.Fatal("peer did not observe close")
	}
}
