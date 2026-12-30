package executor

import (
	"bytes"
	"testing"
)

func TestNativeProviderCreateChangesOnlyTopLevelID(t *testing.T) {
	const id = "a57e09c2-72c3-40ee-9270-b2dd9274e722"
	newTurn := func() *NativeTurn { n := NewNativeTurn("index", "", id, nil); n.ProviderScoped = true; return n }
	const first = `{"type":"response.create",`
	const rest = `"input":[{"event_id":"item-id","content":"preserve spacing:  a  b"}], "instructions":"help","tools":[{"type":"function","name":"f"}],"store":false,"unknown":{"n":1.00}}`
	wire := first + `"event_id":"` + id + `",` + rest
	n := newTurn()
	got, ok := n.ProviderCreate([]byte(wire))
	if !ok || !bytes.Equal(got, []byte(first+rest)) {
		t.Fatal("projection changed bytes outside the local event_id member")
	}
	if _, ok := n.ProviderCreate([]byte(wire)); ok {
		t.Fatal("repeated projection accepted")
	}
	for _, bad := range []string{first + rest, first + `"event_id":12,` + rest, first + `"event_id":"other",` + rest} {
		if _, ok := newTurn().ProviderCreate([]byte(bad)); ok {
			t.Fatal("invalid local correlation accepted")
		}
	}
}

func TestNativeOrderedCustomToolAndQueued(t *testing.T) {
	socket := new(int)
	n := NewNativeTurn("idx", "", "local", nil)
	n.ProviderScoped = true
	p, ok := n.ProviderCreate([]byte(`{"event_id":"local","type":"response.create"}`))
	if !ok || !n.Claim(socket, "auth", "idx", "model", "account", 1, 1, p) {
		t.Fatal("claim")
	}
	queued := []byte(`{"type":"response.queued","response":{"id":"r"}}`)
	if n.Observe(socket, queued) {
		t.Fatal("queued event opened a turn")
	}
	if !n.Observe(socket, []byte(`{"type":"response.created","response":{"id":"r"}}`)) {
		t.Fatal("created")
	}
	if !n.Observe(socket, queued) || n.Observe(socket, []byte(`{"type":"response.queued","response":{"id":"other"}}`)) {
		t.Fatal("queued response identity")
	}
	for _, frame := range []string{`{"type":"response.output_item.added","output_index":0,"item":{"type":"custom_tool_call","id":"ct1"}}`, `{"type":"response.custom_tool_call_input.delta","output_index":0,"item_id":"ct1","delta":"a"}`, `{"type":"response.custom_tool_call_input.done","output_index":0,"item_id":"ct1","input":"a"}`} {
		if !n.Observe(socket, []byte(frame)) {
			t.Fatal("ordered custom tool frame rejected")
		}
	}
	if n.Observe(socket, []byte(`{"type":"response.custom_tool_call_input.delta","output_index":0,"item_id":"ct2","delta":"x"}`)) {
		t.Fatal("conflicting custom tool item accepted")
	}
	if !n.Observe(socket, []byte(`{"type":"response.completed","response":{"id":"r","status":"completed"}}`)) || n.Observe(socket, queued) {
		t.Fatal("terminal boundary")
	}
}

func TestNativeTurnRefusalClosesWriteGate(t *testing.T) {
	turn := NewNativeTurn("index", "", "event", nil)
	sent, _, _, _ := turn.Result()
	if sent {
		t.Fatal("unsubmitted turn reported as sent")
	}
	if turn.BeginDispatch() || turn.Claim(new(int), "a", "index", "model", "account", 1, 1, []byte(`{"event_id":"event"}`)) {
		t.Fatal("a reported refusal left the write gate open")
	}
}

func TestNativeTurnRequiresSameSocketIdentityAndOneWrite(t *testing.T) {
	a, b := new(int), new(int)
	first := NewNativeTurn("index", "", "first", nil)
	claim := func(t *NativeTurn, conn *int, ver uint64, wire string) bool {
		return t.Claim(conn, "a", "index", "model", "account", 1, ver, []byte(wire))
	}
	if !claim(first, a, 1, `{"event_id":"first"}`) {
		t.Fatal("seed refused")
	}
	first.Observe(a, []byte(`{"type":"response.completed","response":{"id":"r1","status":"completed"}}`))
	delta := NewNativeTurn("index", "r1", "next", first)
	const wire = `{"event_id":"next","previous_response_id":"r1"}`
	if claim(delta, b, 1, wire) || claim(delta, a, 2, wire) || !claim(delta, a, 1, wire) || claim(delta, a, 1, wire) {
		t.Fatal("replacement socket, grant generation, or repeat write accepted; or a bound delta refused")
	}
}
func TestNativeTurnUpstreamErrorCorrelation(t *testing.T) {
	const created = `{"type":"response.created","response":{"id":"r1"}}`
	const failure = `{"type":"response.failed","response":{"id":"r1","error":{"code":"unrecognized","message":"private text"}}}`
	for _, tc := range []struct {
		name   string
		frames []string
		want   bool
	}{
		{"created then failed", []string{created, failure}, true},
		{"no created", []string{failure}, false},
		{"other response", []string{created, `{"type":"response.failed","response":{"id":"r2"}}`}, false},
		{"late created", []string{`{"type":"response.output_text.delta"}`, created, failure}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			conn := new(int)
			turn := NewNativeTurn("index", "", "event", nil)
			if !turn.Claim(conn, "a", "index", "model", "account", 1, 1, []byte(`{"event_id":"event"}`)) {
				t.Fatal("claim refused")
			}
			for _, frame := range tc.frames {
				turn.Observe(conn, []byte(frame))
			}
			turn.Result()
			err := turn.UpstreamError()
			if (err != nil) != tc.want || (err != nil && (err.Status != 0 || err.Code != "upstream_error" || err.Message != "Upstream request failed.")) {
				t.Fatal("wrong upstream witness")
			}
		})
	}
}

func TestNativeParentRejectionIsNotAPreWriteRefusal(t *testing.T) {
	const refusal = `{"type":"error","event_id":"next","error":{"type":"invalid_request_error","code":"previous_response_not_found","param":"previous_response_id"}}`
	for _, tc := range []struct {
		name, first, reply string
		want               bool
	}{{"semantic", "", refusal, true}, {"after output", `{"type":"response.output_text.delta"}`, refusal, false}, {"after creation", `{"type":"response.created"}`, refusal, false}, {"text not code", "", `{"type":"error","event_id":"next","error":{"message":"previous_response_not_found"}}`, false}, {"wrong request", "", `{"type":"error","event_id":"other","error":{"type":"invalid_request_error","code":"previous_response_not_found","param":"previous_response_id"}}`, false}} {
		t.Run(tc.name, func(t *testing.T) {
			conn := new(int)
			turn := &NativeTurn{Parent: "r1", EventID: "next", socket: conn, attempted: true}
			if tc.first != "" {
				turn.Observe(conn, []byte(tc.first))
			}
			turn.Observe(conn, []byte(tc.reply))
			sent, rejected, _, _ := turn.Result()
			if !sent || rejected != tc.want {
				t.Fatalf("sent=%v rejected=%v", sent, rejected)
			}
		})
	}
}

// A provider that forgot the parent says so before it starts a response. Only that exact answer has
// the full history sent again on a new connection of the same kind.
func TestNativeProviderMissingParentIsARefusal(t *testing.T) {
	const parent = "resp_parent"
	const refusal = `{"type":"error","status":400,"error":{"type":"invalid_request_error","code":"previous_response_not_found","param":"previous_response_id","message":"Previous response with id 'resp_parent' not found."}}`
	const created = `{"type":"response.created","response":{"id":"resp_next"}}`
	for _, tc := range []struct {
		name, parent string
		frames       []string
		want         bool
	}{
		{"named parent", parent, []string{refusal}, true},
		{"no type, status or message", parent, []string{`{"type":"error","error":{"code":"previous_response_not_found","param":"previous_response_id"}}`}, true},
		{"create without a parent", "", []string{refusal}, false},
		{"after creation", parent, []string{created, refusal}, false},
		{"followed by a response", parent, []string{refusal, created}, false},
		{"another response named", parent, []string{`{"type":"error","error":{"code":"previous_response_not_found","param":"previous_response_id","message":"Previous response with id 'resp_other' not found."}}`}, false},
		{"another parameter", parent, []string{`{"type":"error","error":{"code":"previous_response_not_found","param":"input"}}`}, false},
		{"text, not a code", parent, []string{`{"type":"error","error":{"message":"previous_response_not_found"}}`}, false},
		{"server error", parent, []string{`{"type":"error","status":500,"error":{"code":"previous_response_not_found","param":"previous_response_id"}}`}, false},
		{"another stream", parent, []string{`{"type":"error","stream_id":"other","error":{"code":"previous_response_not_found","param":"previous_response_id"}}`}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			conn := new(int)
			turn := &NativeTurn{ProviderScoped: true, Parent: tc.parent, EventID: "local", socket: conn, attempted: true}
			for _, frame := range tc.frames {
				// The physical reader ends the connection on a frame the turn does not accept.
				if !turn.Observe(conn, []byte(frame)) {
					turn.ProviderViolation()
				}
			}
			sent, rejected, terminal, _ := turn.Result()
			if !sent || rejected != tc.want || terminal != "" || turn.UpstreamError() != nil {
				t.Fatalf("sent=%v rejected=%v terminal=%q", sent, rejected, terminal)
			}
		})
	}
}

// Until the provider begins an answer, the caller may ask again in full over HTTP. From the first
// frame of an answer on, and after any frame that does not belong, it may not.
func TestNativeTurnNotBegun(t *testing.T) {
	const noCredit = `{"type":"error","error":{"type":"insufficient_quota","code":"credit_balance_exhausted","param":null,"message":"You have run out of credits."}}`
	const created = `{"type":"response.created","response":{"id":"resp_next"}}`
	for _, tc := range []struct {
		name    string
		frames  []string
		unsent  bool
		notYet  bool
		failure bool
	}{
		{name: "account without credit", frames: []string{noCredit}, notYet: true},
		{name: "server error", frames: []string{`{"type":"error","status":500,"error":{"type":"server_error"}}`}, notYet: true},
		{name: "connection ended without a frame", notYet: true},
		{name: "nothing was written", unsent: true},
		{name: "answer began", frames: []string{created}},
		{name: "answer began and failed", frames: []string{created, `{"type":"response.failed","response":{"id":"resp_next","error":{"code":"rate_limit_exceeded"}}}`}, failure: true},
		{name: "refusal followed by an answer", frames: []string{noCredit, created}},
		{name: "two refusals", frames: []string{noCredit, noCredit}},
		{name: "error of a response we do not know", frames: []string{`{"type":"error","response_id":"resp_other","error":{"code":"server_error"}}`}},
		{name: "error naming another response", frames: []string{`{"type":"error","error":{"code":"previous_response_not_found","param":"previous_response_id","message":"Previous response with id 'resp_other' not found."}}`}},
		{name: "error naming our parent", frames: []string{`{"type":"error","status":500,"error":{"type":"server_error","message":"Could not continue 'resp_parent'."}}`}, notYet: true},
		{name: "error of another stream", frames: []string{`{"type":"error","stream_id":"other","error":{"code":"server_error"}}`}},
		{name: "output without an answer", frames: []string{`{"type":"response.output_text.delta","delta":"x"}`}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			conn := new(int)
			turn := &NativeTurn{ProviderScoped: true, Parent: "resp_parent", EventID: "local", socket: conn, attempted: !tc.unsent}
			for _, frame := range tc.frames {
				if !turn.Observe(conn, []byte(frame)) {
					turn.ProviderViolation()
				}
			}
			if turn.NotBegun() {
				t.Fatal("reported before the turn was sealed")
			}
			_, rejected, _, _ := turn.Result()
			if got := turn.NotBegun(); got != tc.notYet || rejected || (turn.UpstreamError() != nil) != tc.failure {
				t.Fatalf("not begun=%v rejected=%v failure=%v", got, rejected, turn.UpstreamError())
			}
		})
	}
}

// The first create of a connection names the conversation. A continuation carries only what is new,
// so it keeps that name instead of deriving another one.
func TestNativeTurnKeepsTheCacheIDOfItsConnection(t *testing.T) {
	first := NewNativeTurn("index", "", "one", nil)
	if got := first.CacheID(func() string { return "conversation" }); got != "conversation" {
		t.Fatalf("first create named %q", got)
	}
	next := NewNativeTurn("index", "resp_1", "two", first)
	if got := next.CacheID(func() string { t.Fatal("derived from a delta"); return "" }); got != "conversation" {
		t.Fatalf("continuation named %q", got)
	}
	unnamed := NewNativeTurn("index", "resp_1", "three", NewNativeTurn("index", "", "zero", nil))
	if got := unnamed.CacheID(func() string { t.Fatal("derived from a delta"); return "" }); got != "" {
		t.Fatalf("unnamed connection named %q", got)
	}
}
