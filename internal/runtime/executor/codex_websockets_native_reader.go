package executor

import (
	"sync"

	"github.com/MoeForge/moego/ojson"
	"github.com/gorilla/websocket"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
)

// A v2 reader belongs to one physical connection for its whole lifetime. A read is
// classified here, before queueing. Its destination is captured with the claim;
// an event already accepted for one turn cannot be relabelled on dequeue.
type nativeProviderReader struct {
	mu   sync.Mutex
	conn *websocket.Conn
	dead bool
	turn *cliproxyexecutor.NativeTurn
	ch   chan codexWebsocketRead
	done <-chan struct{}
}

func (s *codexWebsocketSession) claimNative(conn *websocket.Conn, ch chan codexWebsocketRead, t *cliproxyexecutor.NativeTurn, claim func() bool) bool {
	s.connMu.Lock()
	r := s.nativeReader
	current := s.conn == conn && s.readerConn == conn
	s.connMu.Unlock()
	if !current || r == nil || r.conn != conn {
		return false
	}
	active, done := s.activeForConn(conn)
	if active != ch || ch == nil || done == nil {
		return false
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.dead || (r.turn != nil && !r.turn.ProviderHandoff(t)) || !claim() {
		return false
	}
	r.turn, r.ch, r.done = t, ch, done
	return true
}

// nativeProviderNotice recognizes what a ChatGPT-backed relay says about itself between the events of an
// answer, or after it: limits, headers, timings, moderation flags. It is no part of any response, so it
// neither begins one nor counts as a foreign frame.
func nativeProviderNotice(payload []byte) bool {
	if ojson.GetBytesNoCopy(payload, "response").Exists() || ojson.GetBytesNoCopy(payload, "error").Exists() {
		return false
	}
	switch ojson.GetBytesNoCopy(payload, "type").String() {
	case "codex.rate_limits", "codex.response.metadata", "response.metadata", "responsesapi.websocket_timing", "keepalive":
		return true
	}
	return false
}

func (e *CodexWebsocketsExecutor) readNativeProvider(s *codexWebsocketSession, r *nativeProviderReader) {
	for {
		extendCodexWebsocketReadDeadline(r.conn)
		typ, payload, err := r.conn.ReadMessage()
		if err == nil && typ == websocket.TextMessage && nativeProviderNotice(payload) {
			continue
		}
		r.mu.Lock()
		t, ch, done := r.turn, r.ch, r.done
		s.connMu.Lock()
		current := s.conn == r.conn && s.readerConn == r.conn && s.nativeReader == r
		s.connMu.Unlock()
		ok := current && err == nil && typ == websocket.TextMessage && t != nil && t.Observe(r.conn, payload)
		if !ok {
			r.dead = true
			if t != nil && err == nil {
				t.ProviderViolation()
			}
		}
		r.mu.Unlock()
		ev := codexWebsocketRead{conn: r.conn, msgType: typ, payload: payload}
		if !ok {
			ev = codexWebsocketRead{conn: r.conn, err: &cliproxyexecutor.UpstreamWebsocketTurnError{}}
			e.invalidateUpstreamConnWithoutDisconnectNotify(s, r.conn, "native_reader_ended", ev.err)
		}
		if ch != nil {
			select {
			case ch <- ev:
			case <-done:
			}
		}
		if !ok {
			return
		}
	}
}
