package executor

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/MoeForge/moego/ojson"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	antigravitygemini "github.com/router-for-me/CLIProxyAPI/v8/internal/translator/antigravity/gemini"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

const (
	antigravityOfficialWebSearchFixture = "helps/fixtures/antigravity_web_search_request_1_5_32.json"
	antigravityHostedSearchFixture      = "helps/fixtures/antigravity_hosted_executor_search_request.json"
)

var agySearchAuthSeq atomic.Uint64

func agyWebSearchConfig() *config.Config {
	return &config.Config{Antigravity: config.AntigravityConfig{
		ClientProfile: "cli", ContentProfile: "agy", AGYBuiltinTools: "client", AGYToolCatalog: "compact",
	}}
}

func captureAntigravityExecute(t *testing.T, cfg *config.Config, model string, payload []byte, stream bool, models []*registry.ModelInfo) map[string]any {
	t.Helper()
	var mu sync.Mutex
	var captured []byte
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		mu.Lock()
		captured = raw
		mu.Unlock()
		if stream {
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, `data: {"response":{"candidates":[{"content":{"role":"model","parts":[{"text":"ok"}]}}],"modelVersion":"`+model+`","responseId":"resp-test"}}`+"\n\n"+
				`data: {"response":{"candidates":[{"content":{"role":"model","parts":[{"text":""}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":1,"candidatesTokenCount":1,"totalTokenCount":2},"modelVersion":"`+model+`","responseId":"resp-test"}}`+"\n\ndata: [DONE]\n\n")
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"response":{"candidates":[{"content":{"role":"model","parts":[{"text":"ok"}]},"finishReason":"STOP"}],"modelVersion":"`+model+`","responseId":"resp-test"}}`)
	}))
	defer server.Close()
	authID := fmt.Sprintf("auth-official-search-%d", agySearchAuthSeq.Add(1))
	if models == nil {
		models = []*registry.ModelInfo{{ID: "gemini-3.5-flash-lite", SupportsWebSearch: true}, {ID: "gemini-4-neon-high"}}
	}
	reg := registry.GetGlobalRegistry()
	reg.RegisterClient(authID, "antigravity", models)
	t.Cleanup(func() { reg.UnregisterClient(authID) })
	auth := &cliproxyauth.Auth{ID: authID, Provider: "antigravity", Metadata: map[string]any{
		"access_token": "token-test",
		"expired":      time.Now().Add(24 * time.Hour).Format(time.RFC3339),
		"project_id":   "project-redacted",
	}, Attributes: map[string]string{"base_url": server.URL}}
	exec := NewAntigravityExecutor(cfg)
	req := cliproxyexecutor.Request{Model: model, Payload: payload}
	opts := cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatGemini, ResponseFormat: sdktranslator.FormatGemini, Stream: stream}
	if stream {
		result, err := exec.ExecuteStream(context.Background(), auth, req, opts)
		if err != nil {
			t.Fatalf("ExecuteStream: %v", err)
		}
		for chunk := range result.Chunks {
			if chunk.Err != nil {
				t.Fatalf("ExecuteStream chunk: %v", chunk.Err)
			}
		}
	} else if _, err := exec.Execute(context.Background(), auth, req, opts); err != nil {
		t.Fatalf("Execute: %v", err)
	}
	mu.Lock()
	raw := append([]byte(nil), captured...)
	mu.Unlock()
	if len(raw) == 0 {
		t.Fatal("no upstream request captured")
	}
	var body map[string]any
	if err := json.Unmarshal(raw, &body); err != nil {
		t.Fatalf("unmarshal captured: %v body=%s", err, string(raw))
	}
	return body
}

func officialFixtureBody(t *testing.T) map[string]any {
	t.Helper()
	raw, err := os.ReadFile(antigravityOfficialWebSearchFixture)
	if err != nil {
		t.Fatalf("read official fixture: %v", err)
	}
	var body map[string]any
	if err := json.Unmarshal(raw, &body); err != nil {
		t.Fatalf("unmarshal official fixture: %v", err)
	}
	return body
}

func fixtureBytes(t *testing.T, path string) []byte {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read fixture %s: %v", path, err)
	}
	return raw
}

func officialFixtureWithQuery(t *testing.T, query string) map[string]any {
	t.Helper()
	official := officialFixtureBody(t)
	official["request"].(map[string]any)["contents"].([]any)[0].(map[string]any)["parts"].([]any)[0].(map[string]any)["text"] = query
	return official
}

func assertOfficialBody(t *testing.T, got, want map[string]any) {
	t.Helper()
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("final request differs from official capture\nGOT:\n%s\nWANT:\n%s", mustJSON(got), mustJSON(want))
	}
}

func TestAntigravityHostedExecutorBaselineSearchRequestMatchesOfficial(t *testing.T) {
	hosted := fixtureBytes(t, antigravityHostedSearchFixture)
	var hostedBody map[string]any
	if err := json.Unmarshal(hosted, &hostedBody); err != nil {
		t.Fatalf("unmarshal hosted fixture: %v", err)
	}
	query := hostedBody["contents"].([]any)[0].(map[string]any)["parts"].([]any)[0].(map[string]any)["text"].(string)
	for _, stream := range []bool{false, true} {
		t.Run(map[bool]string{false: "Execute", true: "ExecuteStream"}[stream], func(t *testing.T) {
			got := captureAntigravityExecute(t, agyWebSearchConfig(), "gemini-3.5-flash-lite", hosted, stream, nil)
			assertOfficialBody(t, got, officialFixtureWithQuery(t, query))
		})
	}
}

func TestAntigravityGeminiPureGoogleSearchOnlyQueryMayDiffer(t *testing.T) {
	official := officialFixtureBody(t)
	const query = "上海 实时天气 今天"
	payload := []byte(`{"systemInstruction":{"parts":[{"text":"custom search prompt"}]},"contents":[{"role":"user","parts":[{"text":` + jsonString(query) + `}]}],"tools":[{"googleSearch":{}}],"generationConfig":{"maxOutputTokens":4096}}`)

	got := captureAntigravityExecute(t, agyWebSearchConfig(), "gemini-3.5-flash-lite", payload, false, nil)
	gotRequest := got["request"].(map[string]any)
	gotQuery := gotRequest["contents"].([]any)[0].(map[string]any)["parts"].([]any)[0].(map[string]any)["text"].(string)
	if gotQuery != query {
		t.Fatalf("query = %q, want %q", gotQuery, query)
	}
	official["request"].(map[string]any)["contents"].([]any)[0].(map[string]any)["parts"].([]any)[0].(map[string]any)["text"] = query
	assertOfficialBody(t, got, official)
}

func TestAntigravityHostedExecutorShapeVariantsStayLegacy(t *testing.T) {
	base := fixtureBytes(t, antigravityHostedSearchFixture)
	var baseMap map[string]any
	if err := json.Unmarshal(base, &baseMap); err != nil {
		t.Fatalf("unmarshal baseline: %v", err)
	}
	clone := func() map[string]any {
		raw, _ := json.Marshal(baseMap)
		var out map[string]any
		_ = json.Unmarshal(raw, &out)
		return out
	}
	cases := []struct {
		name   string
		body   []byte
		stream bool
	}{
		{"history-then-thought-model-turn", []byte(`{"systemInstruction":{"parts":[{"text":"You are a search executor."}]},"contents":[{"role":"user","parts":[{"text":"EARLIER"}]},{"role":"model","parts":[{"text":"REPLY","thought":true}]}],"tools":[{"googleSearch":{}}],"generationConfig":{"maxOutputTokens":4096}}`), false},
		{"history-then-thought-model-turn-stream", []byte(`{"systemInstruction":{"parts":[{"text":"You are a search executor."}]},"contents":[{"role":"user","parts":[{"text":"EARLIER"}]},{"role":"model","parts":[{"text":"REPLY","thought":true}]}],"tools":[{"googleSearch":{}}],"generationConfig":{"maxOutputTokens":4096}}`), true},
		{"model-first", []byte(`{"systemInstruction":{"parts":[{"text":"You are a search executor."}]},"contents":[{"role":"model","parts":[{"text":"EARLIER"}]}],"tools":[{"googleSearch":{}}],"generationConfig":{"maxOutputTokens":4096}}`), false},
		{"multi-part-user", []byte(`{"systemInstruction":{"parts":[{"text":"You are a search executor."}]},"contents":[{"role":"user","parts":[{"text":"one"},{"text":"two"}]}],"tools":[{"googleSearch":{}}],"generationConfig":{"maxOutputTokens":4096}}`), false},
		{"extra-system-role", func() []byte {
			var m map[string]any
			_ = json.Unmarshal(base, &m)
			m["systemInstruction"].(map[string]any)["role"] = "user"
			raw, _ := json.Marshal(m)
			return raw
		}(), false},
		{"extra-system-part", func() []byte {
			var m map[string]any
			_ = json.Unmarshal(base, &m)
			sys := m["systemInstruction"].(map[string]any)
			sys["parts"] = append(sys["parts"].([]any), map[string]any{"text": "second"})
			raw, _ := json.Marshal(m)
			return raw
		}(), false},
		{"extra-safety-camel", func() []byte {
			m := clone()
			m["safetySettings"] = []any{map[string]any{"category": "HARM_CATEGORY_HARASSMENT", "threshold": "BLOCK_NONE"}}
			raw, _ := json.Marshal(m)
			return raw
		}(), false},
		{"extra-safety-snake", func() []byte {
			m := clone()
			m["safety_settings"] = []any{map[string]any{"category": "HARM_CATEGORY_HARASSMENT", "threshold": "BLOCK_NONE"}}
			raw, _ := json.Marshal(m)
			return raw
		}(), false},
		{"extra-top-level-field", func() []byte {
			m := clone()
			m["extra"] = true
			raw, _ := json.Marshal(m)
			return raw
		}(), false},
		{"missing-system-instruction", func() []byte {
			m := clone()
			delete(m, "systemInstruction")
			raw, _ := json.Marshal(m)
			return raw
		}(), false},
		{"missing-generation-config", func() []byte {
			m := clone()
			delete(m, "generationConfig")
			raw, _ := json.Marshal(m)
			return raw
		}(), false},
		{"extra-generation-config-field", func() []byte {
			m := clone()
			m["generationConfig"].(map[string]any)["temperature"] = 0.5
			raw, _ := json.Marshal(m)
			return raw
		}(), false},
		{"google-search-domain-parameter", func() []byte {
			m := clone()
			tools := m["tools"].([]any)
			tools[0].(map[string]any)["googleSearch"] = map[string]any{"includedDomains": []any{"example.com"}}
			raw, _ := json.Marshal(m)
			return raw
		}(), false},
		{"extra-native-tool", func() []byte {
			m := clone()
			tools := m["tools"].([]any)
			tools[0].(map[string]any)["codeExecution"] = map[string]any{}
			raw, _ := json.Marshal(m)
			return raw
		}(), false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := captureAntigravityExecute(t, agyWebSearchConfig(), "gemini-3.5-flash-lite", tc.body, tc.stream, nil)
			if got["requestType"] == "web_search" {
				t.Fatalf("variant converted to web_search: %s", mustJSON(got))
			}
			if strings.Contains(mustJSONString(got), `"enhancedContent"`) {
				t.Fatalf("variant gained official search tools: %s", mustJSON(got))
			}
		})
	}
	t.Run("model-not-in-account-search-list", func(t *testing.T) {
		models := []*registry.ModelInfo{{ID: "gemini-3.5-flash-lite", SupportsWebSearch: true}, {ID: "gemini-4-neon-high"}}
		got := captureAntigravityExecute(t, agyWebSearchConfig(), "gemini-4-neon-high", base, false, models)
		if got["requestType"] == "web_search" || strings.Contains(mustJSONString(got), `"enhancedContent"`) {
			t.Fatalf("model outside account search list was converted: %s", mustJSON(got))
		}
	})
}

func TestAntigravityGeminiRequestWithFunctionDeclarationsKeepsAGYProfile(t *testing.T) {
	payload := []byte(`{"contents":[{"role":"user","parts":[{"text":"hi"}]}],"tools":[{"functionDeclarations":[{"name":"web_search","description":"search","parameters":{"type":"object","properties":{"query":{"type":"string"}},"required":["query"]}}]}]}`)
	got := captureAntigravityExecute(t, agyWebSearchConfig(), "gemini-4-neon-high", payload, false, nil)
	if got["requestType"] != "custom_agent" {
		t.Fatalf("requestType = %v, want custom_agent (AGY agent profile unchanged)", got["requestType"])
	}
	if !strings.Contains(mustJSONString(got), `"call_mcp_tool"`) {
		t.Fatalf("AGY client builtin declarations missing for function request: %s", mustJSON(got))
	}
}

func buildDirectAntigravityBody(t *testing.T, cfg *config.Config, auth *cliproxyauth.Auth, model string, payload []byte, format sdktranslator.Format, maxOutput int, officialSearch bool) map[string]any {
	t.Helper()
	exec := &AntigravityExecutor{cfg: cfg}
	sel := cliproxyauth.AntigravityModelSelection{ID: model, MaxOutputTokens: maxOutput}
	opts := cliproxyexecutor.Options{SourceFormat: format}
	ctx := withAntigravityRequestOptions(context.Background(), opts, cliproxyexecutor.Request{Model: model, Payload: payload})
	if officialSearch {
		ctx = withAntigravityOfficialGeminiWebSearch(ctx, true)
	}
	built, err := exec.buildRequestForModelDocRouted(ctx, auth, "token", sel, ojson.NewDoc(payload), false, "", "https://example.com", false)
	if err != nil {
		t.Fatalf("build request: %v", err)
	}
	raw, err := io.ReadAll(built.httpReq.Body)
	if err != nil {
		t.Fatalf("read body: %v", err)
	}
	var body map[string]any
	if err := json.Unmarshal(raw, &body); err != nil {
		t.Fatalf("unmarshal body: %v body=%s", err, string(raw))
	}
	return body
}

func TestAntigravityOfficialSearchVariantOutputCapKeepsOfficialShape(t *testing.T) {
	const query = "CLIProxyAPI latest release"
	official := officialFixtureWithQuery(t, query)
	payload := buildAntigravityOfficialWebSearchRequest("gemini-3.5-flash-lite", query)
	auth := &cliproxyauth.Auth{ID: "auth-official-cap", Provider: "antigravity", Metadata: map[string]any{"project_id": "project-redacted"}}
	got := buildDirectAntigravityBody(t, agyWebSearchConfig(), auth, "gemini-3.5-flash-lite", payload, sdktranslator.FormatGemini, 4096, true)
	assertOfficialBody(t, got, official)
}

func TestAntigravityTypedWebSearchKeepsVariantOutputCap(t *testing.T) {
	payload := []byte(`{"requestType":"web_search","request":{"contents":[{"role":"user","parts":[{"text":"query"}]}],"tools":[{"googleSearch":{"enhancedContent":{"imageSearch":{"maxResultCount":5}}}}],"generationConfig":{"candidateCount":1,"maxOutputTokens":8192}}}`)
	auth := &cliproxyauth.Auth{ID: "auth-typed-web-search", Provider: "antigravity", Metadata: map[string]any{"project_id": "project-1"}}
	got := buildDirectAntigravityBody(t, agyWebSearchConfig(), auth, "gemini-3.5-flash-lite", payload, sdktranslator.FormatOpenAIResponse, 4096, false)
	gen, _ := got["request"].(map[string]any)["generationConfig"].(map[string]any)
	if gen["maxOutputTokens"] != float64(4096) {
		t.Fatalf("typed web_search maxOutputTokens = %v, want 4096 (same as -3): %s", gen["maxOutputTokens"], mustJSON(got))
	}
}

func TestAntigravityNativeCustomAgentAndInteractionsSearchAreNotRewritten(t *testing.T) {
	for _, format := range []sdktranslator.Format{sdktranslator.FormatAntigravity, sdktranslator.FormatInteractions} {
		t.Run(format.String(), func(t *testing.T) {
			payload := []byte(`{"requestType":"custom_agent","request":{"contents":[{"role":"user","parts":[{"text":"query"}]}],"tools":[{"googleSearch":{}}]}}`)
			auth := &cliproxyauth.Auth{ID: "auth-native-search", Provider: "antigravity", Metadata: map[string]any{"project_id": "project-1"}}
			got := buildDirectAntigravityBody(t, agyWebSearchConfig(), auth, "gemini-3.5-flash-lite", payload, format, 0, false)
			if got["requestType"] != "custom_agent" {
				t.Fatalf("requestType = %v, want custom_agent unchanged", got["requestType"])
			}
			if strings.Contains(mustJSONString(got), `"enhancedContent"`) {
				t.Fatalf("non-Gemini request was rewritten to official search shape: %s", mustJSON(got))
			}
		})
	}
}

func jsonString(value string) string {
	raw, _ := json.Marshal(value)
	return string(raw)
}

func mustJSONString(value any) string {
	raw, _ := json.Marshal(value)
	return string(raw)
}

func mustJSON(value any) string {
	raw, _ := json.MarshalIndent(value, "", "  ")
	return string(raw)
}

func TestAntigravityGeminiWebSearchResponseKeepsGroundingMetadata(t *testing.T) {
	const fixturePath = "helps/fixtures/antigravity_web_search_response_1_5_32.json"
	raw, err := os.ReadFile(fixturePath)
	if err != nil {
		t.Fatalf("read official response fixture: %v", err)
	}
	out := antigravitygemini.ConvertAntigravityResponseToGeminiNonStream(context.Background(), "gemini-3.5-flash-lite", nil, nil, raw, nil)
	var got map[string]any
	if err := json.Unmarshal(out, &got); err != nil {
		t.Fatalf("unmarshal engine response: %v body=%s", err, string(out))
	}
	var upstream map[string]any
	if err := json.Unmarshal(raw, &upstream); err != nil {
		t.Fatalf("unmarshal fixture: %v", err)
	}
	gotCandidates, _ := got["candidates"].([]any)
	if len(gotCandidates) == 0 {
		t.Fatalf("engine response has no candidates: %s", string(out))
	}
	gotCandidate, _ := gotCandidates[0].(map[string]any)
	gotGrounding, ok := gotCandidate["groundingMetadata"].(map[string]any)
	if !ok {
		t.Fatalf("engine response lost groundingMetadata: %s", string(out))
	}
	upstreamResponse, _ := upstream["response"].(map[string]any)
	upstreamCandidates, _ := upstreamResponse["candidates"].([]any)
	wantGrounding := upstreamCandidates[0].(map[string]any)["groundingMetadata"]
	if !reflect.DeepEqual(gotGrounding, wantGrounding) {
		gotJSON, _ := json.MarshalIndent(gotGrounding, "", "  ")
		wantJSON, _ := json.MarshalIndent(wantGrounding, "", "  ")
		t.Fatalf("groundingMetadata changed\nGOT:\n%s\nWANT:\n%s", gotJSON, wantJSON)
	}
	if gotCandidate["finishReason"] != "STOP" {
		t.Fatalf("finishReason = %v, want STOP", gotCandidate["finishReason"])
	}
}
