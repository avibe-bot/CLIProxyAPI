package openai

import (
	"context"
	"fmt"
	"github.com/MoeForge/moego/json"
	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/gorilla/websocket"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/buildinfo"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	runtimeexecutor "github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor"
	sdkaccess "github.com/router-for-me/CLIProxyAPI/v8/sdk/access"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/api/handlers"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestNativeV2Wire(t *testing.T) {
	for _, mode := range []string{"text", "tool", "before", "wrong-id", "duplicate", "foreign", "peer-close", "transport-lost", "parent-lost", "relay-notices", "ready-only"} {
		t.Run(mode, func(t *testing.T) {
			negative := mode == "foreign"
			prefix, model, routed := "a", "sample", "a/sample"
			makeCreate := func() map[string]any {
				return map[string]any{"type": "response.create", "event_id": uuid.NewString(), "model": routed, "input": []any{map[string]any{"role": "user", "content": "hello"}}, "stream": true}
			}
			seed, delta := makeCreate(), makeCreate()
			delta["previous_response_id"] = "resp_1"
			if negative {
				seed["fixture_unknown_parameter"] = true
			}
			sizes := make(chan int, 2)
			byteMatches := 0
			var writes, posts, sockets, rejects, commits, parents atomic.Int32
			peer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != "GET" {
					posts.Add(1)
					w.WriteHeader(405)
					return
				}
				if r.Header.Get("Authorization") != "Bearer fixture-a" {
					t.Error("wrong principal")
					return
				}
				c, e := (&websocket.Upgrader{}).Upgrade(w, r, nil)
				if e != nil {
					return
				}
				defer c.Close()
				sockets.Add(1)
				for {
					_, b, e := c.ReadMessage()
					if e != nil {
						return
					}
					i := writes.Add(1)
					if i > 2 {
						t.Error("unexpected extra write")
						return
					}
					sizes <- len(b)
					var frame map[string]any
					if json.Unmarshal(b, &frame) != nil {
						t.Error("invalid upstream JSON")
						return
					}
					bad := false
					for k := range frame {
						switch k {
						case "type", "model", "input", "instructions", "tools", "stream", "store", "include", "max_output_tokens", "previous_response_id", "parallel_tool_calls", "reasoning", "text", "prompt_cache_key", "tool_choice", "service_tier":
						default:
							bad = true
						}
					}
					if frame["type"] != "response.create" || frame["model"] != model {
						t.Error("unexpected provider route")
					}
					if i == 1 {
						if _, present := frame["previous_response_id"]; present {
							t.Error("seed parent")
						}
						t.Logf("seed event_present=%t foreign_present=%t", frame["event_id"] != nil, frame["fixture_unknown_parameter"] != nil)
					} else if frame["previous_response_id"] == "resp_1" {
						parents.Add(1)
					} else {
						t.Error("parent mismatch")
					}
					if bad {
						rejects.Add(1)
						_ = c.WriteJSON(map[string]any{"type": "error", "error": map[string]string{"type": "invalid_request_error", "code": "unknown_parameter"}})
						return
					}
					if mode == "parent-lost" && i == 2 {
						_ = c.WriteJSON(map[string]any{"type": "error", "status": 400, "error": map[string]string{"code": "previous_response_not_found", "param": "previous_response_id", "message": "Previous response with id 'resp_1' not found."}})
						return
					}
					id := fmt.Sprintf("resp_%d", i)
					response := map[string]any{"id": id, "status": "in_progress"}
					if i > 1 {
						response["previous_response_id"] = "resp_1"
					}
					if mode == "peer-close" {
						_ = c.WriteControl(websocket.CloseMessage, websocket.FormatCloseMessage(1008, "synthetic-private-reason"), time.Now().Add(time.Second))
						return
					}
					if mode == "transport-lost" {
						return
					}
					conflict := map[string]any{"type": "response.output_text.delta", "output_index": 0, "content_index": 0, "item_id": "foreign-item", "delta": "out-of-window"}
					if mode == "before" {
						_ = c.WriteJSON(conflict)
					}
					// Seen on a ChatGPT-backed relay on 2026-12-30, in this order.
					notice := func(kinds ...string) {
						for _, kind := range kinds {
							if mode == "relay-notices" {
								_ = c.WriteJSON(map[string]any{"type": kind, "response_id": id})
							}
						}
					}
					notice("codex.rate_limits", "codex.response.metadata")
					_ = c.WriteJSON(map[string]any{"type": "response.created", "response": response})
					if mode == "duplicate" {
						_ = c.WriteJSON(map[string]any{"type": "response.created", "response": response})
					}
					if mode == "wrong-id" {
						conflict["response_id"] = "other-response"
						_ = c.WriteJSON(conflict)
					}
					response["status"] = "completed"
					response["output"] = []any{}
					notice("response.metadata", "responsesapi.websocket_timing")
					if mode == "text" {
						itemID := fmt.Sprintf("msg_%d", i)
						item := map[string]any{"type": "message", "id": itemID, "status": "in_progress", "role": "assistant", "content": []any{}}
						_ = c.WriteJSON(map[string]any{"type": "response.output_item.added", "output_index": 0, "item": item, "sequence_number": 1})
						_ = c.WriteJSON(map[string]any{"type": "response.output_text.delta", "item_id": itemID, "output_index": 0, "content_index": 0, "delta": "ok", "sequence_number": 2})
						item["status"], item["content"] = "completed", []any{map[string]any{"type": "output_text", "text": "ok", "annotations": []any{}}}
						response["output"] = []any{item}
					}
					if mode == "tool" {
						itemID := fmt.Sprintf("fc_%d", i)
						item := map[string]any{"type": "function_call", "id": itemID, "call_id": fmt.Sprintf("call_%d", i), "name": "fixture", "arguments": "", "status": "in_progress"}
						_ = c.WriteJSON(map[string]any{"type": "response.output_item.added", "output_index": 0, "item": item, "sequence_number": 1})
						_ = c.WriteJSON(map[string]any{"type": "response.function_call_arguments.delta", "output_index": 0, "item_id": itemID, "delta": "{}", "sequence_number": 2})
						_ = c.WriteJSON(map[string]any{"type": "response.function_call_arguments.done", "output_index": 0, "item_id": itemID, "arguments": "{}", "name": "fixture", "sequence_number": 3})
						item["arguments"], item["status"] = "{}", "completed"
						_ = c.WriteJSON(map[string]any{"type": "response.output_item.done", "output_index": 0, "item": item, "sequence_number": 4})
						response["output"] = []any{item}
					}
					_ = c.WriteJSON(map[string]any{"type": "response.completed", "response": response})
					notice("codex.rate_limits") // between two turns
				}
			}))
			defer peer.Close()
			cfg := &config.Config{}
			m := coreauth.NewManager(nil, nil, nil)
			m.SetConfig(cfg)
			m.RegisterExecutor(runtimeexecutor.NewCodexAutoExecutor(cfg))
			id := t.Name()
			_, e := m.Register(context.Background(), &coreauth.Auth{ID: id, Prefix: prefix, Provider: "codex", Status: coreauth.StatusActive, Attributes: map[string]string{"api_key": "fixture-a", "base_url": peer.URL, "websockets": "true"}})
			if e != nil {
				t.Fatal(e)
			}
			reg := registry.GetGlobalRegistry()
			reg.RegisterClient(id, "codex", []*registry.ModelInfo{{ID: routed}})
			defer reg.UnregisterClient(id)
			h := NewOpenAIResponsesAPIHandler(handlers.NewBaseAPIHandlers(&cfg.SDKConfig, m))
			h.AccessManager = sdkaccess.NewManager()
			h.AccessManager.SetProviders([]sdkaccess.Provider{&revocableWebsocketAccessProvider{}})
			router := gin.New()
			router.GET("/v1/responses", h.ResponsesWebsocket)
			sv := httptest.NewServer(router)
			defer sv.Close()
			protocol := nativeResponsesV2
			cl, _, e := (&websocket.Dialer{Subprotocols: []string{protocol}}).Dial("ws"+strings.TrimPrefix(sv.URL, "http")+"/v1/responses", http.Header{"Authorization": {"Bearer key-1"}, nativeModelHeader: {routed}, nativePrefixHeader: {prefix}})
			if e != nil {
				t.Fatal(e)
			}
			defer cl.Close()
			read := func() map[string]any {
				_ = cl.SetReadDeadline(time.Now().Add(5 * time.Second))
				var v map[string]any
				if e := cl.ReadJSON(&v); e != nil {
					t.Fatal(e)
				}
				return v
			}
			ready := read()
			if cl.Subprotocol() != protocol || ready["type"] != "native.ready" || (protocol == "responses.native.v2" && (ready["capability"] != protocol || ready["engine_version"] != buildinfo.Version || len(ready) != 8)) {
				t.Fatal("not ready")
			}
			if writes.Load() != 0 || sockets.Load() != 0 || posts.Load() != 0 {
				t.Fatal("upstream activity before create")
			}
			if mode == "ready-only" {
				return
			}
			var disposition any
			visibleDeltas := 0
			for index, body := range []map[string]any{seed, delta} {
				if e := cl.WriteJSON(body); e != nil {
					t.Fatal(e)
				}
				for {
					v := read()
					if v["event_id"] != body["event_id"] {
						t.Fatal("wrong internal correlation")
					}
					if v["type"] == "native.event" {
						e, _ := v["event"].(map[string]any)
						if kind, _ := e["type"].(string); strings.HasPrefix(kind, "codex.") || strings.HasPrefix(kind, "responsesapi.") || kind == "response.metadata" {
							t.Fatal("notice passed on as part of the answer")
						}
						if e["delta"] == "out-of-window" {
							t.Fatal("foreign output leaked")
						}
						if e["type"] == "response.output_text.delta" || e["type"] == "response.function_call_arguments.delta" {
							expectedKind, value, item := "response.output_text.delta", "ok", fmt.Sprintf("msg_%d", index+1)
							if mode == "tool" {
								expectedKind, value, item = "response.function_call_arguments.delta", "{}", fmt.Sprintf("fc_%d", index+1)
							}
							if e["type"] != expectedKind || e["item_id"] != item || e["delta"] != value {
								t.Fatal("wrong downstream delta")
							}
							visibleDeltas++
						}
						continue
					}
					if v["type"] == "native.committed" && v["generation"] == ready["generation"] {
						if size := <-sizes; v["frame_bytes"] != float64(size) {
							t.Fatal("receipt size mismatch")
						}
						byteMatches++
						commits.Add(1)
					} else {
						if v["type"] != "native.rejected" || len(v) != 3 {
							t.Fatal("unexpected receipt or exposed diagnostic")
						}
						disposition = v["disposition"]
					}
					break
				}
				if disposition != nil {
					break
				}
			}
			t.Logf("receipt_byte_matches=%d", byteMatches)
			t.Logf("sockets=%d physical_writes=%d HTTP=%d rejected=%d commits=%d parent_matches=%d unknown=%t", sockets.Load(), writes.Load(), posts.Load(), rejects.Load(), commits.Load(), parents.Load(), disposition == "unknown")
			if posts.Load() != 0 || sockets.Load() != 1 {
				t.Fatal("alternate send")
			}
			t.Logf("delivered_deltas=%d", visibleDeltas)
			// The connection ended before the provider began an answer: the caller sends in full over HTTP.
			if mode == "peer-close" || mode == "transport-lost" {
				if disposition != "not_begun" || writes.Load() != 1 || commits.Load() != 0 || visibleDeltas != 0 {
					t.Fatalf("lost connection reported as %v", disposition)
				}
				return
			}
			if mode == "before" || mode == "duplicate" || mode == "wrong-id" {
				if disposition != "unknown" || writes.Load() != 1 || commits.Load() != 0 || visibleDeltas != 0 {
					t.Fatal("ambiguous stream accepted")
				}
				return
			}
			if mode == "parent-lost" {
				if disposition != "parent_rejected" || writes.Load() != 2 || commits.Load() != 1 || parents.Load() != 1 {
					t.Fatalf("lost parent reported as %v", disposition)
				}
				return
			}
			if !negative && (mode == "text" || mode == "tool") && visibleDeltas != 2 {
				t.Fatal("missing live delta")
			}
			if negative {
				if writes.Load() != 1 || rejects.Load() != 1 || commits.Load() != 0 || disposition != "not_begun" {
					t.Fatal("unknown field accepted or sent twice on this connection")
				}
			} else if commits.Load() != 2 || parents.Load() != 1 || rejects.Load() != 0 || writes.Load() != 2 {
				t.Fatal("expected seed and continuation commits")
			}
		})
	}
}
