package openai

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/MoeForge/moego/json"
	"github.com/MoeForge/moego/ojson"
	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/gorilla/websocket"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	runtimeexecutor "github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor"
	sdkaccess "github.com/router-for-me/CLIProxyAPI/v8/sdk/access"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/api/handlers"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

func TestNativeResponsesRouteConformance(t *testing.T) {
	failures := map[string]struct {
		kind, code, message string
		status              int
	}{
		"auth":    {"error", "unauthorized", "Upstream authentication failed.", 401},
		"quota":   {"error", "rate_limited", "Upstream rate limit exceeded.", 429},
		"server":  {"response.failed", "server_error", "Upstream service error.", 500},
		"partial": {"response.incomplete", "incomplete", "Upstream response incomplete.", 0},
	}
	for _, mode := range []string{"auth", "quota", "server", "partial", "revoked-error", "wrong-event", "bound", "config-reloaded", "executor-replaced", "http-only", "rotate-before-seed", "rotate-before-delta", "account-change", "override", "case", "no-principal", "denied", "rotated-caller", "revoked-at-terminal", "semantic", "close-only"} {
		t.Run(mode, func(t *testing.T) {
			var posts, sockets, creates, wrong atomic.Int32
			policy := &revocableWebsocketAccessProvider{}
			if mode == "denied" {
				policy.deniedModel = "a/sample"
			}
			sizes := make(chan int, 3)
			up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != http.MethodGet {
					posts.Add(1)
					w.WriteHeader(405)
					return
				}
				if mode == "http-only" {
					w.WriteHeader(426)
					return
				}
				if r.Header.Get("Authorization") != "Bearer fixture-a" {
					wrong.Add(1)
				}
				c, err := (&websocket.Upgrader{}).Upgrade(w, r, nil)
				if err != nil {
					return
				}
				defer c.Close()
				sockets.Add(1)
				for i := 1; ; i++ {
					_, b, e := c.ReadMessage()
					if e != nil {
						return
					}
					creates.Add(1)
					sizes <- len(b)
					g := func(k string) string { return ojson.GetBytesNoCopy(b, k).String() }
					if _, err := uuid.Parse(g("event_id")); err != nil {
						t.Error("v1 peer did not receive the local event_id")
					}
					if g("model") != "sample" || g("type") != "response.create" || (i == 2 && g("previous_response_id") != "resp-1") {
						wrong.Add(1)
					}
					if f, ok := failures[mode]; ok || mode == "wrong-event" || mode == "revoked-error" {
						if mode == "revoked-error" {
							f = failures["auth"]
							policy.revoked.Store(true)
						}
						errData := map[string]any{"type": "server_error", "message": "Bearer fixture-a; private-request-text", "status_code": f.status}
						frame := map[string]any{"type": f.kind, "event_id": g("event_id"), "error": errData}
						if mode == "wrong-event" {
							frame["type"], frame["event_id"] = "error", uuid.NewString()
						}
						if f.kind == "response.failed" || f.kind == "response.incomplete" {
							_ = c.WriteJSON(map[string]any{"type": "response.created", "response": map[string]any{"id": "resp-current", "status": "in_progress"}})
							delete(frame, "event_id")
							delete(frame, "error")
							frame["response"] = map[string]any{"id": "resp-current", "status": strings.TrimPrefix(f.kind, "response."), "error": errData}
							if mode == "partial" {
								delete(errData, "type")
							}
						}
						_ = c.WriteJSON(frame)
						return
					}
					if i == 2 && (mode == "semantic" || mode == "close-only") {
						if mode == "semantic" {
							_ = c.WriteJSON(map[string]any{"type": "error", "event_id": g("event_id"), "error": map[string]string{"code": "previous_response_not_found", "type": "invalid_request_error", "param": "previous_response_id"}})
						}
						_ = c.WriteMessage(websocket.CloseMessage, websocket.FormatCloseMessage(1008, ""))
						return
					}
					if mode == "revoked-at-terminal" {
						policy.revoked.Store(true)
					}
					_ = c.WriteJSON(map[string]any{"type": "response.completed", "response": map[string]any{"id": fmt.Sprintf("resp-%d", i), "status": "completed", "output": []any{}}})
				}
			}))
			defer up.Close()
			cfg := &config.Config{}
			m := coreauth.NewManager(nil, nil, nil)
			m.SetConfig(cfg)
			m.RegisterExecutor(runtimeexecutor.NewCodexAutoExecutor(cfg))
			ids := map[string]string{}
			reg := registry.GetGlobalRegistry()
			for _, p := range []string{"a", "b"} {
				id := t.Name() + p
				ids[p] = id
				attrs := map[string]string{"api_key": "fixture-" + p, "base_url": up.URL, "websockets": "true"}
				if mode == "override" && p == "a" {
					attrs["header:Authorization"] = "Bearer fixture-b"
				}
				_, e := m.Register(context.Background(), &coreauth.Auth{ID: id, Prefix: p, Provider: "codex", Status: coreauth.StatusActive, Attributes: attrs})
				if e != nil {
					t.Fatal(e)
				}
				reg.RegisterClient(id, "codex", []*registry.ModelInfo{{ID: p + "/sample"}})
				defer reg.UnregisterClient(id)
			}
			h := NewOpenAIResponsesAPIHandler(handlers.NewBaseAPIHandlers(&cfg.SDKConfig, m))
			if mode != "no-principal" {
				h.AccessManager = sdkaccess.NewManager()
				h.AccessManager.SetProviders([]sdkaccess.Provider{policy})
			}
			router := gin.New()
			router.GET("/v1/responses", h.ResponsesWebsocket)
			server := httptest.NewServer(router)
			defer server.Close()
			dial := websocket.Dialer{Subprotocols: []string{nativeResponsesProtocol}}
			model := "a/sample"
			if mode == "case" {
				model = "a/SAMPLE"
			}
			w, resp, e := dial.Dial("ws"+strings.TrimPrefix(server.URL, "http")+"/v1/responses", http.Header{"Authorization": {"Bearer key-1"}, nativeModelHeader: {model}, nativePrefixHeader: {"a"}})
			if mode == "denied" || mode == "no-principal" {
				if w != nil {
					w.Close()
				}
				if e == nil || resp == nil || resp.StatusCode != 403 || sockets.Load() != 0 {
					t.Fatal("no routing authority")
				}
				return
			}
			if mode == "case" {
				if w != nil {
					w.Close()
				}
				if e == nil || resp == nil || resp.StatusCode != 409 || creates.Load() != 0 {
					t.Fatal("case variant must fail admission")
				}
				return
			}
			if e != nil {
				t.Fatal(e)
			}
			defer w.Close()
			if w.Subprotocol() != nativeResponsesProtocol {
				t.Fatal("no negotiation")
			}
			next := func() []byte {
				t.Helper()
				_ = w.SetReadDeadline(time.Now().Add(4 * time.Second))
				_, b, e := w.ReadMessage()
				if e != nil {
					t.Fatal(e)
				}
				return b
			}
			get := func(b []byte, k string) string { return ojson.GetBytesNoCopy(b, k).String() }
			ready := next()
			var fields map[string]json.RawMessage
			if err := json.Unmarshal(ready, &fields); err != nil || len(fields) != 6 {
				t.Fatal("unexpected v1 READY shape")
			}
			for _, key := range []string{"type", "generation", "auth_index", "registration_epoch", "credential_version", "model"} {
				if _, exists := fields[key]; !exists {
					t.Fatalf("missing v1 READY key %s", key)
				}
			}
			a, _ := m.GetByID(ids["a"])
			if get(ready, "type") != "native.ready" || get(ready, "auth_index") != a.Index || get(ready, "model") != "a/sample" || sockets.Load() != 0 {
				t.Fatal("invalid admission")
			}
			rotate := func() {
				t.Helper()
				old, _ := m.GetByID(ids["a"])
				old.Attributes["api_key"] = "fixture-replacement"
				if _, e := m.Register(context.Background(), old); e != nil {
					t.Fatal(e)
				}
			}
			turn := func(parent string) []byte {
				t.Helper()
				id := uuid.NewString()
				msg := map[string]any{"type": "response.create", "model": "a/sample", "event_id": id, "input": []any{}}
				if parent != "" {
					msg["previous_response_id"] = parent
				}
				if e := w.WriteJSON(msg); e != nil {
					t.Fatal(e)
				}
				for {
					b := next()
					if get(b, "event_id") != id {
						t.Fatal("uncorrelated reply")
					}
					if get(b, "type") != "native.event" {
						return b
					}
				}
			}
			if mode == "config-reloaded" {
				m.SetConfig(&config.Config{})
			}
			if mode == "rotate-before-seed" {
				rotate()
			}
			if mode == "account-change" {
				old, _ := m.GetByID(ids["a"])
				old.Metadata = map[string]any{"account_id": "fixture-other"}
				if _, e := m.Update(context.Background(), old); e != nil {
					t.Fatal(e)
				}
			}
			if mode == "rotated-caller" {
				policy.rotated.Store(true)
			}
			var alternate websocketDirectCaptureExecutor
			if mode == "executor-replaced" {
				m.RegisterExecutor(&alternate)
			}
			seed := turn("")
			if f, ok := failures[mode]; ok {
				if get(seed, "type") != "native.upstream_error" || get(seed, "code") != f.code || get(seed, "message") != f.message || get(seed, "status") != fmt.Sprint(f.status) || strings.Contains(string(seed), "fixture-a") || strings.Contains(string(seed), "private-request-text") || creates.Load() != 1 || posts.Load() != 0 {
					t.Fatal("missing or unsafe upstream error receipt")
				}
				return
			}
			if mode == "wrong-event" {
				if get(seed, "disposition") != "unknown" {
					t.Fatal("uncorrelated refusal")
				}
				return
			}
			if mode == "executor-replaced" {
				alternate.mu.Lock()
				n := len(alternate.payloads)
				alternate.mu.Unlock()
				if n != 0 || get(seed, "disposition") != "not_sent" {
					t.Fatalf("alternate dispatches=%d; refusal required before dispatch", n)
				}
				return
			}
			if mode == "revoked-at-terminal" || mode == "revoked-error" {
				if get(seed, "disposition") != "unknown" || creates.Load() != 1 {
					t.Fatal("revoked receipt")
				}
				return
			}
			if mode == "config-reloaded" || mode == "rotated-caller" || mode == "account-change" || mode == "override" || mode == "http-only" || mode == "rotate-before-seed" {
				if get(seed, "disposition") != "not_sent" || creates.Load() != 0 || posts.Load() != 0 {
					t.Fatal("seed delivered or no pre-write refusal")
				}
				return
			}
			if get(seed, "type") != "native.committed" || get(seed, "response_id") != "resp-1" || get(seed, "generation") != get(ready, "generation") || ojson.GetBytesNoCopy(seed, "frame_bytes").Int() != int64(<-sizes) {
				t.Fatalf("seed result=%s disposition=%s socket=%d creates=%d", get(seed, "type"), get(seed, "disposition"), sockets.Load(), creates.Load())
			}
			if mode == "rotate-before-delta" {
				rotate()
			}
			delta := turn("resp-1")
			want := ""
			count := int32(2)
			switch mode {
			case "semantic":
				want = "parent_rejected"
			case "close-only":
				want = "unknown"
			case "rotate-before-delta":
				want = "not_sent"
				count = 1
			case "bound":
				if get(delta, "type") != "native.committed" || get(delta, "response_id") != "resp-2" {
					t.Fatal("no second commit")
				}
			}
			if get(delta, "disposition") != want || posts.Load() != 0 || wrong.Load() != 0 || sockets.Load() != 1 || creates.Load() != count {
				t.Fatalf("classification=%s want=%s creates=%d sockets=%d wrong=%d posts=%d", get(delta, "disposition"), want, creates.Load(), sockets.Load(), wrong.Load(), posts.Load())
			}
		})
	}
}
