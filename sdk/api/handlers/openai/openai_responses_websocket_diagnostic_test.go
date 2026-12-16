package openai

import "testing"

// The peer controls both the error body and the type field. Only known event
// names may be included in ordinary diagnostics; request-detail logging is separate.
func TestResponsesWebsocketDiagnosticTypeIsAllowlisted(t *testing.T) {
	for _, it := range []struct{ frame, want string }{{`{"type":"error","error":{"message":"synthetic marker"}}`, "error"}, {`{"type":"synthetic marker"}`, "other"}, {`{"type":{"detail":"synthetic marker"}}`, "other"}} {
		if got := websocketPayloadEventType([]byte(it.frame)); got != it.want {
			t.Fatal("diagnostic event type was not restricted to known scalar values")
		}
	}
}
