package openai

import (
	"context"
	"net/http"
	"strings"
	"time"

	"github.com/MoeForge/moego/json"
	"github.com/MoeForge/moego/ojson"
	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/gorilla/websocket"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/buildinfo"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/logging"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/api/handlers"
	executor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
)

const nativeResponsesProtocol = "responses.native.v1"
const nativeResponsesV2 = "responses.native.v2"
const nativeModelHeader = "X-Responses-Model"
const nativePrefixHeader = "X-Responses-Prefix"

type nativeGrant struct {
	id, index, account            string
	modelEpoch, epoch, credential uint64
}

// Count exact registered identities, not just those temporarily available: a cooled or disabled
// sibling must not cause a different principal to appear unique for a previously admitted Source.
func (h *OpenAIResponsesAPIHandler) nativeGrant(prefix, model string) (nativeGrant, bool) {
	var found nativeGrant
	for _, a := range h.AuthManager.List() {
		if a == nil || a.Prefix != prefix {
			continue
		}
		models, modelEpoch := registry.GetGlobalRegistry().GetModelsAndEpochForClient(a.ID)
		exact := false
		for _, registered := range models {
			if registered != nil && registered.ID == model {
				exact = true
				break
			}
		}
		if !exact {
			continue
		}
		if found.id != "" || a.Provider != "codex" || a.ID == "" || a.Index == "" || a.Disabled || !websocketUpstreamSupportsIncrementalInput(a.Attributes, a.Metadata) || !responsesWebsocketAuthAvailableForModel(a, model, time.Now()) {
			return nativeGrant{}, false
		}
		account, _ := a.Metadata["account_id"].(string)
		found = nativeGrant{id: a.ID, index: a.Index, account: account, modelEpoch: modelEpoch, epoch: a.RegistrationEpoch, credential: a.CredentialVersion}
	}
	return found, found.id != ""
}

func wantsNativeResponses(req *http.Request) bool {
	for _, p := range websocket.Subprotocols(req) {
		if p == nativeResponsesProtocol || p == nativeResponsesV2 {
			return true
		}
	}
	return false
}

// The strictly negotiated dialect has a separate engine-control namespace. Upstream data
// is always nested in event, even if the upstream sends an object resembling a receipt.
// A socket carries one serialized chain. New roots always get a new connection.
func (h *OpenAIResponsesAPIHandler) nativeResponses(c *gin.Context) {
	prefix, model := c.GetHeader(nativePrefixHeader), c.GetHeader(nativeModelHeader)
	if prefix == "" || len(prefix) > 128 || strings.Contains(prefix, "/") || len(model) > 512 || !strings.HasPrefix(model, prefix+"/") || len(model) <= len(prefix)+1 || len(c.Request.Header.Values(nativePrefixHeader)) != 1 || len(c.Request.Header.Values(nativeModelHeader)) != 1 {
		c.AbortWithStatus(http.StatusBadRequest)
		return
	}
	if h == nil || h.BaseAPIHandler == nil || h.AuthManager == nil || h.AuthManager.HomeEnabled() {
		c.AbortWithStatus(http.StatusNotImplemented)
		return
	}
	route, _ := json.Marshal(map[string]string{"model": model, "type": "response.create"})
	caller, authErr := h.authenticateResponsesWebsocketTurn(c, c.Request, route, model, false)
	if authErr != nil || caller == "" {
		c.AbortWithStatus(http.StatusForbidden)
		return
	}
	routeUnchanged := h.AuthManager.NativeRouteUnchanged("codex")
	grant, ok := h.nativeGrant(prefix, model)
	if !ok || !routeUnchanged() {
		c.AbortWithStatus(http.StatusConflict)
		return
	}
	idx := grant.index
	up := responsesWebsocketUpgrader
	up.Subprotocols = []string{nativeResponsesV2, nativeResponsesProtocol}
	conn, err := up.Upgrade(c.Writer, c.Request, nil)
	if err != nil {
		return
	}
	defer func() { _ = conn.Close() }()
	conn.SetReadLimit(64 << 20)
	session := uuid.NewString()
	defer h.AuthManager.CloseExecutionSession(session)
	ctx, stop := context.WithCancel(logging.WithDeferredAPIRequestCaptureDisabled(c.Request.Context()))
	defer stop()
	// A reader owns cancellation, including when the upstream stalls. Only one pending
	// frame is buffered; callers must wait for the commit before sending a continuation.
	frames := make(chan []byte, 1)
	go func() {
		defer stop()
		defer close(frames)
		for {
			typ, raw, e := conn.ReadMessage()
			if e != nil || typ != websocket.TextMessage {
				return
			}
			select {
			case frames <- raw:
			case <-ctx.Done():
				return
			default:
				return
			}
		}
	}()
	var prior *executor.NativeTurn
	var parent, lastEvent string
	generation := uuid.NewString()
	ready := map[string]any{"type": "native.ready", "generation": generation, "auth_index": idx, "registration_epoch": grant.epoch, "credential_version": grant.credential, "model": model}
	v2 := conn.Subprotocol() == nativeResponsesV2
	if v2 {
		ready["capability"], ready["engine_version"] = nativeResponsesV2, buildinfo.Version
	}
	if err := conn.WriteJSON(ready); err != nil {
		return
	}
	for {
		var raw []byte
		select {
		case <-ctx.Done():
			return
		case r, ok := <-frames:
			if !ok {
				return
			}
			raw = r
		}
		get := func(k string) string { return ojson.GetBytesNoCopy(raw, k).String() }
		event := get("event_id")
		requested := get("model")
		prev := get("previous_response_id")
		reject := func(disposition string) {
			_ = conn.WriteJSON(map[string]any{"type": "native.rejected", "event_id": event, "disposition": disposition})
		}
		if _, err := uuid.Parse(event); err != nil || len(event) != 36 || event == lastEvent || !json.Valid(raw) || get("type") != "response.create" || requested != model || prev != parent || (prior == nil && ojson.GetBytesNoCopy(raw, "previous_response_id").Exists()) || !ojson.GetBytesNoCopy(raw, "input").IsArray() || ojson.GetBytesNoCopy(raw, "generate").Exists() || ojson.GetBytesNoCopy(raw, "stream_id").Exists() {
			reject("not_sent")
			return
		}
		lastEvent = event
		if got, e := h.authenticateResponsesWebsocketTurn(c, c.Request, raw, requested, true); e != nil || got != caller {
			reject("not_sent")
			return
		}
		current, ok := h.nativeGrant(prefix, model)
		if !routeUnchanged() || !ok || current != grant {
			reject("not_sent")
			return
		}
		body, e := normalizeResponsesWebsocketPassthroughRequest(raw, requested)
		if e != nil {
			reject("not_sent")
			return
		}
		turn := executor.NewNativeTurn(idx, prev, event, prior)
		turn.ProviderScoped = v2
		turn.ExpectedModel = strings.TrimPrefix(model, prefix+"/")
		authorized := func() bool {
			got, e := h.authenticateResponsesWebsocketTurn(c, c.Request, raw, requested, false)
			return e == nil && got == caller
		}
		turn.CheckGrant = func(id, index string, epoch, version uint64) bool {
			if id != grant.id || index != grant.index || epoch != grant.epoch || version != grant.credential {
				return false
			}
			current, ok := h.nativeGrant(prefix, model)
			return ok && current == grant && authorized() && routeUnchanged()
		}
		base := context.WithValue(ctx, "gin", c)
		cli, cancel := h.GetContextWithCancel(h, c, base)
		cli = handlers.WithPinnedAuthID(cli, grant.id)
		cli = handlers.WithExecutionSessionID(cli, session)
		cli = executor.WithNativeTurn(executor.WithDownstreamWebsocket(cli), turn)
		if prior != nil {
			cli = executor.WithRequiredUpstreamWebsocket(cli)
		}
		data, _, errs := h.ExecuteStreamWithAuthManager(cli, h.HandlerType(), requested, body, "")
		var terminal string
		failed := false
		visible := false
		for data != nil || errs != nil {
			select {
			case <-ctx.Done():
				cancel()
				return
			case e, ok := <-errs:
				if !ok {
					errs = nil
					continue
				}
				if e != nil {
					failed = true
					data = nil
					errs = nil
				}
			case chunk, ok := <-data:
				if !ok {
					data = nil
					continue
				}
				for _, f := range websocketJSONPayloadsFromChunk(chunk) {
					kind := ojson.GetBytesNoCopy(f, "type").String()
					if kind == "error" || kind == "response.failed" || kind == "response.incomplete" {
						failed = true
						continue
					}
					if failed {
						continue
					}
					visible = true
					if kind == "response.completed" {
						terminal = ojson.GetBytesNoCopy(f, "response.id").String()
					}
					if err := conn.WriteJSON(map[string]any{"type": "native.event", "event_id": event, "event": json.RawMessage(f)}); err != nil {
						cancel()
						return
					}
				}
			}
		}
		cancel()
		sent, missing, observed, n := turn.Result()
		failure := turn.UpstreamError()
		if failure != nil || failed || !sent || terminal == "" || observed != terminal {
			class := "unknown"
			if !sent {
				class = "not_sent"
			} else if missing && !visible {
				class = "parent_rejected"
			} else if !visible && turn.NotBegun() {
				class = "not_begun"
			} else if failure != nil && authorized() && routeUnchanged() {
				current, ok := h.nativeGrant(prefix, model)
				if ok && current == grant {
					_ = conn.WriteJSON(map[string]any{"type": "native.upstream_error", "event_id": event, "status": failure.Status, "code": failure.Code, "message": failure.Message})
					return
				}
			}
			reject(class)
			return
		}
		current, ok = h.nativeGrant(prefix, model)
		if !ok || current != grant || !authorized() || !routeUnchanged() {
			reject("unknown")
			return
		}
		if err := conn.WriteJSON(map[string]any{"type": "native.committed", "event_id": event, "auth_index": idx, "generation": generation, "registration_epoch": grant.epoch, "credential_version": grant.credential, "model": requested, "response_id": terminal, "frame_bytes": n}); err != nil {
			return
		}
		turn.ForgetHistory()
		prior = turn
		parent = terminal
	}
}
