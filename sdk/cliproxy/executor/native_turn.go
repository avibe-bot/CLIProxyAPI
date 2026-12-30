package executor

import (
	"context"
	"crypto/sha256"
	"strings"
	"sync"

	"github.com/MoeForge/moego/ojson"
)

// NativeTurn is a per-create, process-local witness. Only the native executor may
// claim the write. No retry, including a retry in an outer scheduler, gets a second claim.
// The concrete socket reference is never serialized. A seed has no prior socket.
type NativeTurn struct {
	ProviderScoped                                    bool // negotiated at the local socket, never read from a model frame
	prepared                                          bool
	providerItems                                     map[int64]string
	providerInvalid                                   bool
	providerDigest                                    [sha256.Size]byte
	ExpectedIndex, ExpectedModel, Parent, EventID     string
	CheckGrant                                        func(id, index string, epoch, version uint64) bool
	prior                                             *NativeTurn
	mu                                                sync.Mutex
	socket                                            any
	identity                                          nativeIdentity
	dispatched, attempted, observed, rejected, sealed bool
	terminal, responseID                              string
	failure                                           *NativeUpstreamError
	bytes                                             int
	cacheID                                           string
}
type nativeIdentity struct {
	ID, Index, Model, Account string
	Epoch, Version            uint64
}
type nativeTurnKey struct{}

func NewNativeTurn(index, parent, event string, prior *NativeTurn) *NativeTurn {
	t := &NativeTurn{ExpectedIndex: index, Parent: parent, EventID: event, prior: prior}
	if prior != nil {
		prior.mu.Lock()
		t.cacheID = prior.cacheID
		prior.mu.Unlock()
	}
	return t
}

// CacheID is the prompt cache identity of this connection's chain. The first create carries the whole
// conversation and names it as an HTTP request would, so that a new connection, or HTTP, finds what the
// provider already has. A later create carries only what is new and keeps the first one's.
func (t *NativeTurn) CacheID(first func() string) string {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.cacheID == "" && t.Parent == "" {
		t.cacheID = first()
	}
	return t.cacheID
}
func WithNativeTurn(ctx context.Context, t *NativeTurn) context.Context {
	return context.WithValue(ctx, nativeTurnKey{}, t)
}
func NativeTurnFrom(ctx context.Context) *NativeTurn {
	if ctx == nil {
		return nil
	}
	t, _ := ctx.Value(nativeTurnKey{}).(*NativeTurn)
	return t
}

// BeginDispatch consumes this turn's single dispatch slot, including a failed dial.
// It is not evidence that a model frame was written.
func (t *NativeTurn) BeginDispatch() bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.sealed || t.dispatched {
		return false
	}
	t.dispatched = true
	return true
}

// ProviderCreate projects only the internal correlation field out of the final provider frame.
// Claim must still validate these exact bytes under the physical writer lock.
func (t *NativeTurn) ProviderCreate(frame []byte) ([]byte, bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if !t.ProviderScoped || t.sealed || t.prepared || t.attempted {
		return nil, false
	}
	d := ojson.NewDoc(frame)
	id := d.Get("event_id")
	if id.Type != ojson.String || id.String() != t.EventID || d.Delete("event_id") != nil {
		return nil, false
	}
	projected := d.Bytes()
	if ojson.GetBytesNoCopy(projected, "event_id").Exists() {
		return nil, false
	}
	t.providerDigest, t.prepared = sha256.Sum256(projected), true
	return projected, true
}

func (t *NativeTurn) Claim(conn any, id, index, model, account string, epoch, version uint64, wire []byte) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	ident := nativeIdentity{id, index, model, account, epoch, version}
	if t.sealed || t.attempted || conn == nil || index != t.ExpectedIndex || id == "" || model == "" {
		return false
	}
	if t.ProviderScoped {
		if !t.prepared || sha256.Sum256(wire) != t.providerDigest || ojson.GetBytesNoCopy(wire, "event_id").Exists() {
			return false
		}
	} else if ojson.GetBytesNoCopy(wire, "event_id").String() != t.EventID {
		return false
	}
	if ojson.GetBytesNoCopy(wire, "previous_response_id").String() != t.Parent {
		return false
	}
	if t.prior != nil {
		p := t.prior
		p.mu.Lock()
		ok := p.socket == conn && p.identity == ident && p.terminal == t.Parent && t.Parent != ""
		p.mu.Unlock()
		if !ok {
			return false
		}
	} else if t.Parent != "" {
		return false
	}
	if t.CheckGrant != nil && !t.CheckGrant(id, index, epoch, version) {
		return false
	}
	t.socket = conn
	t.identity = ident
	t.attempted = true
	t.bytes = len(wire)
	return true
}

// Observe reads the actual upstream frames, before translation, buffering, or logging.
func (t *NativeTurn) Observe(conn any, raw []byte) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.sealed || !t.attempted || t.socket != conn {
		return false
	}
	if t.ProviderScoped {
		return t.observeProviderFrame(raw)
	}
	get := func(k string) string { return ojson.GetBytesNoCopy(raw, k).String() }
	kind := get("type")
	event, response := get("event_id"), get("response.id")
	if kind == "response.created" && !t.observed && len(response) <= 1024 && response != t.Parent && (event == "" || event == t.EventID) {
		t.responseID = response
	}
	if t.failure == nil && t.terminal == "" && get("stream_id") == "" && (event == t.EventID || (event == "" && response != "" && response == t.responseID)) && (response == "" || t.responseID == "" || response == t.responseID) {
		switch kind {
		case "error", "response.failed", "response.incomplete":
			t.failure = nativeUpstreamError(raw, kind)
		}
	}
	if !t.observed && t.Parent != "" && kind == "error" && get("error.type") == "invalid_request_error" && get("error.code") == "previous_response_not_found" && get("error.param") == "previous_response_id" && get("event_id") == t.EventID && get("stream_id") == "" {
		t.rejected = true
	}
	t.observed = true
	if kind == "response.completed" && get("response.status") == "completed" {
		t.terminal = get("response.id")
	}
	return true
}

// observeProviderFrame runs under the turn lock, before translation or downstream visibility.
// A provider event_id names its own event, never our local create. An error before response.created
// refuses this create: the socket carries one serialized chain and the turn before it has completed.
// ProviderHandoff is checked with the physical reader locked and before the new writer claims.
func (t *NativeTurn) ProviderHandoff(next *NativeTurn) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	return next.prior == t && t.sealed && !t.providerInvalid && t.terminal != "" && next.Parent == t.terminal
}

// A late frame revokes reuse, not a receipt already handed to the client.
func (t *NativeTurn) ProviderViolation() {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.providerInvalid = true
	if !t.sealed {
		t.terminal = ""
		t.failure = nil
		t.rejected = false
	}
}

// refusesMissingParent recognizes the provider's own answer that it no longer holds the parent this
// create continues from. The provider keeps that state only in the connection's memory, so losing it
// is ordinary. The answer needs no event ID to be ours: the socket carries one serialized chain, the
// turn before this one has already completed, and only a create that names a parent can be refused for
// it. It precedes any response, so the provider ran nothing and the full history may be sent once.
func (t *NativeTurn) refusesMissingParent(raw []byte) bool {
	get := func(key string) string { return ojson.GetBytesNoCopy(raw, key).String() }
	if t.observed || t.Parent == "" || get("response.id") != "" || get("response_id") != "" ||
		get("error.code") != "previous_response_not_found" || get("error.param") != "previous_response_id" {
		return false
	}
	if kind := get("error.type"); kind != "" && kind != "invalid_request_error" {
		return false
	}
	status := ojson.GetBytesNoCopy(raw, "status")
	return !status.Exists() || status.Int() == 400 || status.Int() == 404
}

// namesAnotherResponse: the message is free text, but one that names a response other than our
// parent is about another create.
func (t *NativeTurn) namesAnotherResponse(raw []byte) bool {
	message := ojson.GetBytesNoCopy(raw, "error.message").String()
	return strings.Contains(message, "resp_") && (t.Parent == "" || !strings.Contains(message, t.Parent))
}

func (t *NativeTurn) observeProviderFrame(raw []byte) bool {
	get := func(key string) string { return ojson.GetBytesNoCopy(raw, key).String() }
	kind, response, outer := get("type"), get("response.id"), get("response_id")
	if t.providerInvalid || t.terminal != "" || t.failure != nil || get("stream_id") != "" || response != "" && outer != "" && response != outer {
		return false
	}
	if kind == "error" && !t.observed && response == "" && outer == "" && !t.namesAnotherResponse(raw) {
		// Nothing may follow a refusal: with observed set and no response ID, any later
		// frame is a violation, which withdraws the rejection and NotBegun again.
		t.rejected = t.refusesMissingParent(raw)
		t.observed = true
		return true
	}
	if kind == "response.created" {
		if t.observed || response == "" || len(response) > 1024 || response == t.Parent || (get("response.previous_response_id") != "" && get("response.previous_response_id") != t.Parent) {
			return false
		}
		t.observed, t.responseID = true, response
		return true
	}
	if response == "" {
		response = outer
	}
	if !t.observed || t.responseID == "" || (response != "" && response != t.responseID) {
		return false
	}
	switch kind {
	case "error", "response.failed", "response.incomplete":
		if response != t.responseID {
			return false
		}
		t.failure = nativeUpstreamError(raw, kind)
	case "response.completed":
		if get("response.status") != "completed" || get("response.id") != t.responseID {
			return false
		}
		t.terminal = t.responseID
	case "response.in_progress", "response.queued":
		return response == t.responseID
	case "response.output_item.added", "response.output_item.done", "response.content_part.added", "response.content_part.done", "response.output_text.delta", "response.output_text.done", "response.function_call_arguments.delta", "response.function_call_arguments.done", "response.custom_tool_call_input.delta", "response.custom_tool_call_input.done", "response.refusal.delta", "response.refusal.done", "response.reasoning_summary_part.added", "response.reasoning_summary_part.done", "response.reasoning_summary_text.delta", "response.reasoning_summary_text.done", "response.reasoning_text.delta", "response.reasoning_text.done", "response.web_search_call.in_progress", "response.web_search_call.searching", "response.web_search_call.completed", "response.output_text.annotation.added":
		i := ojson.GetBytesNoCopy(raw, "output_index")
		item, outerItem := get("item.id"), get("item_id")
		if item != "" && outerItem != "" && item != outerItem {
			return false
		}
		if item == "" {
			item = outerItem
		}
		if item != "" {
			if i.Type != ojson.Number || i.Int() < 0 || i.Float() != float64(i.Int()) || len(item) > 1024 {
				return false
			}
			if t.providerItems == nil {
				t.providerItems = make(map[int64]string)
			}
			if prior := t.providerItems[i.Int()]; prior != "" && prior != item {
				return false
			}
			if _, exists := t.providerItems[i.Int()]; !exists && len(t.providerItems) >= 4096 {
				return false
			}
			t.providerItems[i.Int()] = item
		}
	default:
		return false
	}
	return true
}

// NativeUpstreamError contains only bounded local renderings, never provider text.
type NativeUpstreamError struct {
	Status  int    `json:"status"`
	Code    string `json:"code"`
	Message string `json:"message"`
}

func nativeUpstreamError(raw []byte, kind string) *NativeUpstreamError {
	e := &NativeUpstreamError{Code: "upstream_error", Message: "Upstream request failed."}
	for _, path := range []string{"status", "status_code", "error.status", "error.status_code", "response.error.status", "response.error.status_code", "body.status", "body.status_code", "body.error.status", "body.error.status_code"} {
		v := ojson.GetBytesNoCopy(raw, path)
		if n := v.Int(); v.Type == ojson.Number && n >= 400 && n <= 599 && v.Float() == float64(n) {
			e.Status = int(n)
			break
		}
	}
	prefix := "error."
	if kind != "error" {
		prefix = "response.error."
	}
	matches := func(a, b string) bool {
		for _, key := range []string{"code", "type"} {
			s := ojson.GetBytesNoCopy(raw, prefix+key).String()
			if s == a || s == b {
				return true
			}
		}
		return false
	}
	switch {
	case e.Status == 401 || (e.Status == 0 && matches("invalid_api_key", "authentication_error")):
		e.Code, e.Message = "unauthorized", "Upstream authentication failed."
	case e.Status == 403 || (e.Status == 0 && matches("permission_denied", "permission_error")):
		e.Code, e.Message = "forbidden", "Upstream denied the request."
	case e.Status == 429 || (e.Status == 0 && matches("rate_limit_exceeded", "rate_limit_error")):
		e.Code, e.Message = "rate_limited", "Upstream rate limit exceeded."
	case e.Status >= 500 || (e.Status == 0 && matches("server_error", "internal_server_error")):
		e.Code, e.Message = "server_error", "Upstream service error."
	case kind == "response.incomplete":
		e.Code, e.Message = "incomplete", "Upstream response incomplete."
	}
	return e
}

// UpstreamError returns only a sealed turn's immutable upstream witness.
func (t *NativeTurn) UpstreamError() *NativeUpstreamError {
	t.mu.Lock()
	defer t.mu.Unlock()
	if !t.sealed {
		return nil
	}
	return t.failure
}

func (t *NativeTurn) Result() (attempted, rejected bool, terminal string, size int) {
	t.mu.Lock()
	defer t.mu.Unlock()
	// A refusal must close the gate, not merely sample its current state.
	t.sealed = true
	return t.attempted, t.rejected, t.terminal, t.bytes
}

// NotBegun reports, on a sealed turn, that the provider began no answer to the written create: it
// refused first, as an account without credit is, or the connection ended without a usable frame.
// The full request may then go out once over HTTP, which also sends again until an answer begins.
func (t *NativeTurn) NotBegun() bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.ProviderScoped && t.sealed && t.attempted && !t.providerInvalid && t.responseID == ""
}

// ForgetHistory bounds a connection to one previous terminal receipt.
func (t *NativeTurn) ForgetHistory() {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.prior = nil
	// The grant callback captures this create's authorization context and body.
	// Neither is part of a completed socket's continuation receipt.
	t.CheckGrant = nil
}
