package executor

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"reflect"
	"strings"
	"testing"

	"github.com/MoeForge/moego/ojson"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor/helps"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

const antigravityOfficialWebSearchFixture = "helps/fixtures/antigravity_web_search_request_1_5_32.json"

func agyWebSearchConfig() *config.Config {
	return &config.Config{Antigravity: config.AntigravityConfig{
		ClientProfile: "cli", ContentProfile: "agy", AGYBuiltinTools: "client", AGYToolCatalog: "compact",
	}}
}

func buildAntigravityGeminiFinalBody(t *testing.T, cfg *config.Config, model string, payload []byte) map[string]any {
	t.Helper()
	return buildAntigravityGeminiFinalBodyWithMaxOutput(t, cfg, model, payload, 0)
}

func buildAntigravityGeminiFinalBodyWithMaxOutput(t *testing.T, cfg *config.Config, model string, payload []byte, maxOutput int) map[string]any {
	t.Helper()
	return buildAntigravityGeminiFinalBodyWithSource(t, cfg, model, payload, payload, maxOutput)
}

func buildAntigravityGeminiFinalBodyWithSource(t *testing.T, cfg *config.Config, model string, payload, original []byte, maxOutput int) map[string]any {
	t.Helper()
	env := sdktranslator.RequestEnvelope{Format: sdktranslator.FormatGemini, Model: model, Body: payload}
	out := helps.TranslateRequestEnvelopeWithCodexMultiAgentV2(context.Background(), http.Header{}, cfg, sdktranslator.FormatGemini, sdktranslator.FormatAntigravity, env)
	if out.Err != nil {
		t.Fatalf("translate: %v", out.Err)
	}
	const authID = "auth-official-search"
	reg := registry.GetGlobalRegistry()
	reg.RegisterClient(authID, "antigravity", []*registry.ModelInfo{
		{ID: "gemini-3.5-flash-lite", SupportsWebSearch: true},
		{ID: "gemini-4-neon-high"},
	})
	t.Cleanup(func() { reg.UnregisterClient(authID) })
	auth := &cliproxyauth.Auth{ID: authID, Provider: "antigravity", Metadata: map[string]any{"project_id": "project-redacted"}}
	exec := &AntigravityExecutor{cfg: cfg}
	sel := cliproxyauth.AntigravityModelSelection{ID: model, MaxOutputTokens: maxOutput}
	opts := cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatGemini, OriginalRequest: original}
	ctx := withAntigravityRequestOptions(context.Background(), opts, cliproxyexecutor.Request{Model: model, Payload: payload})
	built, err := exec.buildRequestForModelDocRouted(ctx, auth, "token", sel, ojson.NewDoc(out.Body), false, "", "https://example.com", false)
	if err != nil {
		t.Fatalf("build request: %v", err)
	}
	raw, err := io.ReadAll(built.httpReq.Body)
	if err != nil {
		t.Fatalf("read body: %v", err)
	}
	var body map[string]any
	if err := json.Unmarshal(raw, &body); err != nil {
		t.Fatalf("unmarshal final body: %v body=%s", err, string(raw))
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

func TestAntigravityGeminiPureGoogleSearchMatchesOfficialWebSearchRequest(t *testing.T) {
	official := officialFixtureBody(t)
	query := official["request"].(map[string]any)["contents"].([]any)[0].(map[string]any)["parts"].([]any)[0].(map[string]any)["text"].(string)
	// The Avibe executor's current hosted_executor payload: its own system prompt and maxOutputTokens.
	payload := []byte(`{"systemInstruction":{"parts":[{"text":"You are a search executor. Search the web once for the user's query with Google Search."}]},"contents":[{"role":"user","parts":[{"text":` + jsonString(query) + `}]}],"tools":[{"googleSearch":{}}],"generationConfig":{"maxOutputTokens":4096}}`)

	got := buildAntigravityGeminiFinalBody(t, agyWebSearchConfig(), "gemini-3.5-flash-lite", payload)

	if !reflect.DeepEqual(got, official) {
		gotJSON, _ := json.MarshalIndent(got, "", "  ")
		wantJSON, _ := json.MarshalIndent(official, "", "  ")
		t.Fatalf("final Gemini search request differs from official capture\nGOT:\n%s\nWANT:\n%s", gotJSON, wantJSON)
	}
}

func TestAntigravityGeminiPureGoogleSearchOnlyQueryMayDiffer(t *testing.T) {
	official := officialFixtureBody(t)
	const query = "上海 实时天气 今天"
	payload := []byte(`{"systemInstruction":{"parts":[{"text":"custom search prompt"}]},"contents":[{"role":"user","parts":[{"text":` + jsonString(query) + `}]}],"tools":[{"googleSearch":{}}],"generationConfig":{"maxOutputTokens":4096}}`)

	got := buildAntigravityGeminiFinalBody(t, agyWebSearchConfig(), "gemini-3.5-flash-lite", payload)
	gotRequest := got["request"].(map[string]any)
	gotQuery := gotRequest["contents"].([]any)[0].(map[string]any)["parts"].([]any)[0].(map[string]any)["text"].(string)
	if gotQuery != query {
		t.Fatalf("query = %q, want %q", gotQuery, query)
	}
	officialRequest := official["request"].(map[string]any)
	officialRequest["contents"].([]any)[0].(map[string]any)["parts"].([]any)[0].(map[string]any)["text"] = query
	if !reflect.DeepEqual(got, official) {
		gotJSON, _ := json.MarshalIndent(got, "", "  ")
		wantJSON, _ := json.MarshalIndent(official, "", "  ")
		t.Fatalf("final Gemini search request differs beyond query\nGOT:\n%s\nWANT:\n%s", gotJSON, wantJSON)
	}
}

func TestAntigravityGeminiRequestWithFunctionDeclarationsKeepsAGYProfile(t *testing.T) {
	payload := []byte(`{"contents":[{"role":"user","parts":[{"text":"hi"}]}],"tools":[{"functionDeclarations":[{"name":"web_search","description":"search","parameters":{"type":"object","properties":{"query":{"type":"string"}},"required":["query"]}}]}]}`)
	got := buildAntigravityGeminiFinalBody(t, agyWebSearchConfig(), "gemini-4-neon-high", payload)
	if got["requestType"] != "custom_agent" {
		t.Fatalf("requestType = %v, want custom_agent (AGY agent profile unchanged)", got["requestType"])
	}
	raw, _ := json.Marshal(got)
	if !strings.Contains(string(raw), `"call_mcp_tool"`) {
		t.Fatalf("AGY client builtin declarations missing for function request: %s", raw)
	}
}

func jsonString(value string) string {
	raw, _ := json.Marshal(value)
	return string(raw)
}

func TestAntigravityGeminiPureGoogleSearchOfficialShapeWithVariantOutputCap(t *testing.T) {
	official := officialFixtureBody(t)
	query := official["request"].(map[string]any)["contents"].([]any)[0].(map[string]any)["parts"].([]any)[0].(map[string]any)["text"].(string)
	payload := []byte(`{"systemInstruction":{"parts":[{"text":"custom search prompt"}]},"contents":[{"role":"user","parts":[{"text":` + jsonString(query) + `}]}],"tools":[{"googleSearch":{}}],"generationConfig":{"maxOutputTokens":4096}}`)

	got := buildAntigravityGeminiFinalBodyWithMaxOutput(t, agyWebSearchConfig(), "gemini-3.5-flash-lite", payload, 4096)

	if !reflect.DeepEqual(got, official) {
		gotJSON, _ := json.MarshalIndent(got, "", "  ")
		wantJSON, _ := json.MarshalIndent(official, "", "  ")
		t.Fatalf("variant max-output cap changed official search request\nGOT:\n%s\nWANT:\n%s", gotJSON, wantJSON)
	}
}

func TestAntigravityHostedExecutorSearchPayloadConvertsWithExactQuery(t *testing.T) {
	official := officialFixtureBody(t)
	const query = "CLIProxyAPI latest release"
	// Exact JSON built by Avibe core/handlers/model_hub/hosted_executor.executor_request for web_search.
	hosted := []byte(`{"systemInstruction": {"parts": [{"text": "You are a search executor. Search the web once for the user's query with Google Search. Then list what you found as a numbered list, most relevant first. For each result, write one or two sentences stating what the page says about the query, and cite the result in each sentence. Write nothing else."}]}, "contents": [{"role": "user", "parts": [{"text": "CLIProxyAPI latest release"}]}], "tools": [{"googleSearch": {}}], "generationConfig": {"maxOutputTokens": 4096}}`)

	got := buildAntigravityGeminiFinalBody(t, agyWebSearchConfig(), "gemini-3.5-flash-lite", hosted)
	if got["requestType"] != "web_search" {
		t.Fatalf("requestType = %v, want web_search (hosted executor payload must satisfy conversion)", got["requestType"])
	}
	gotRequest := got["request"].(map[string]any)
	gotQuery := gotRequest["contents"].([]any)[0].(map[string]any)["parts"].([]any)[0].(map[string]any)["text"].(string)
	if gotQuery != query {
		t.Fatalf("engine search query = %q, want exact web_search query %q", gotQuery, query)
	}
	officialRequest := official["request"].(map[string]any)
	officialRequest["contents"].([]any)[0].(map[string]any)["parts"].([]any)[0].(map[string]any)["text"] = query
	if !reflect.DeepEqual(got, official) {
		gotJSON, _ := json.MarshalIndent(got, "", "  ")
		wantJSON, _ := json.MarshalIndent(official, "", "  ")
		t.Fatalf("hosted executor request after conversion differs from official shape beyond query\nGOT:\n%s\nWANT:\n%s", gotJSON, wantJSON)
	}
}

func TestAntigravityGeminiPureSearchDoesNotConvertOutsideOnePlainUserQuery(t *testing.T) {
	cfg := agyWebSearchConfig()
	cases := []struct {
		name     string
		model    string
		payload  string
		original string
	}{
		{
			name:    "conversation-history",
			model:   "gemini-3.5-flash-lite",
			payload: `{"contents":[{"role":"user","parts":[{"text":"earlier question"}]},{"role":"model","parts":[{"text":"earlier reply"}]},{"role":"user","parts":[{"text":"final query"}]}],"tools":[{"googleSearch":{}}]}`,
		},
		{
			name:    "model-first",
			model:   "gemini-3.5-flash-lite",
			payload: `{"contents":[{"role":"model","parts":[{"text":"earlier model text"}]}],"tools":[{"googleSearch":{}}]}`,
		},
		{
			name:    "multi-part-user",
			model:   "gemini-3.5-flash-lite",
			payload: `{"contents":[{"role":"user","parts":[{"text":"first part"},{"text":"second part"}]}],"tools":[{"googleSearch":{}}]}`,
		},
		{
			name:    "google-search-with-domain-parameter",
			model:   "gemini-3.5-flash-lite",
			payload: `{"contents":[{"role":"user","parts":[{"text":"query"}]}],"tools":[{"googleSearch":{"includedDomains":["example.com"]}}]}`,
		},
		{
			name:     "caller-safety-settings",
			model:    "gemini-3.5-flash-lite",
			payload:  `{"contents":[{"role":"user","parts":[{"text":"query"}]}],"tools":[{"googleSearch":{}}]}`,
			original: `{"contents":[{"role":"user","parts":[{"text":"query"}]}],"tools":[{"googleSearch":{}}],"safetySettings":[{"category":"HARM_CATEGORY_HARASSMENT","threshold":"BLOCK_NONE"}]}`,
		},
		{
			name:    "model-not-in-account-search-list",
			model:   "gemini-4-neon-high",
			payload: `{"contents":[{"role":"user","parts":[{"text":"query"}]}],"tools":[{"googleSearch":{}}]}`,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			original := tc.original
			if original == "" {
				original = tc.payload
			}
			got := buildAntigravityGeminiFinalBodyWithSource(t, cfg, tc.model, []byte(tc.payload), []byte(original), 0)
			if got["requestType"] == "web_search" {
				t.Fatalf("request was converted to web_search: %s", mustJSON(got))
			}
			tools, _ := json.Marshal(got["request"])
			if strings.Contains(string(tools), `"enhancedContent"`) {
				t.Fatalf("request got official search tools despite failing conversion guard: %s", mustJSON(got))
			}
		})
	}
}

func TestAntigravityTypedWebSearchKeepsVariantOutputCap(t *testing.T) {
	payload := []byte(`{"requestType":"web_search","request":{"contents":[{"role":"user","parts":[{"text":"query"}]}],"tools":[{"googleSearch":{"enhancedContent":{"imageSearch":{"maxResultCount":5}}}}],"generationConfig":{"candidateCount":1,"maxOutputTokens":8192}}}`)
	auth := &cliproxyauth.Auth{ID: "auth-typed-web-search", Provider: "antigravity", Metadata: map[string]any{"project_id": "project-1"}}
	opts := cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatOpenAIResponse}
	ctx := withAntigravityRequestOptions(context.Background(), opts, cliproxyexecutor.Request{Model: "gemini-3.5-flash-lite", Payload: payload})
	sel := cliproxyauth.AntigravityModelSelection{ID: "gemini-3.5-flash-lite", MaxOutputTokens: 4096}
	built, err := (&AntigravityExecutor{cfg: agyWebSearchConfig()}).buildRequestForModelDocRouted(ctx, auth, "token", sel, ojson.NewDoc(payload), false, "", "https://example.com", false)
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
	gen, _ := body["request"].(map[string]any)["generationConfig"].(map[string]any)
	maxOut, _ := gen["maxOutputTokens"].(float64)
	if maxOut != 4096 {
		t.Fatalf("typed web_search maxOutputTokens = %v, want 4096 (same as -3): %s", gen["maxOutputTokens"], mustJSON(body))
	}
}

func TestAntigravityNativeCustomAgentAndInteractionsSearchAreNotRewritten(t *testing.T) {
	for _, format := range []sdktranslator.Format{sdktranslator.FormatAntigravity, sdktranslator.FormatInteractions} {
		t.Run(format.String(), func(t *testing.T) {
			payload := []byte(`{"requestType":"custom_agent","request":{"contents":[{"role":"user","parts":[{"text":"query"}]}],"tools":[{"googleSearch":{}}]}}`)
			auth := &cliproxyauth.Auth{ID: "auth-native-search", Provider: "antigravity", Metadata: map[string]any{"project_id": "project-1"}}
			opts := cliproxyexecutor.Options{SourceFormat: format}
			ctx := withAntigravityRequestOptions(context.Background(), opts, cliproxyexecutor.Request{Model: "gemini-3.5-flash-lite", Payload: payload})
			built, err := (&AntigravityExecutor{cfg: agyWebSearchConfig()}).buildRequestForModelDocRouted(ctx, auth, "token", cliproxyauth.AntigravityModelSelection{ID: "gemini-3.5-flash-lite"}, ojson.NewDoc(payload), false, "", "https://example.com", false)
			if err != nil {
				t.Fatalf("build request: %v", err)
			}
			raw, _ := io.ReadAll(built.httpReq.Body)
			var body map[string]any
			if err := json.Unmarshal(raw, &body); err != nil {
				t.Fatalf("unmarshal body: %v body=%s", err, string(raw))
			}
			if body["requestType"] != "custom_agent" {
				t.Fatalf("requestType = %v, want custom_agent unchanged", body["requestType"])
			}
			if strings.Contains(string(raw), `"enhancedContent"`) || strings.Contains(string(raw), `"systemInstruction":{"role":"user","parts":[{"text":"You are a search engine bot`) {
				t.Fatalf("non-Gemini request was rewritten to official search shape: %s", raw)
			}
		})
	}
}

func mustJSON(value any) string {
	raw, _ := json.MarshalIndent(value, "", "  ")
	return string(raw)
}
