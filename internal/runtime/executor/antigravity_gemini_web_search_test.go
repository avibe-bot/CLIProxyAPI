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
	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor/helps"
	antigravitygemini "github.com/router-for-me/CLIProxyAPI/v8/internal/translator/antigravity/gemini"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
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
	env := sdktranslator.RequestEnvelope{Format: sdktranslator.FormatGemini, Model: model, Body: payload}
	out := helps.TranslateRequestEnvelopeWithCodexMultiAgentV2(context.Background(), http.Header{}, cfg, sdktranslator.FormatGemini, sdktranslator.FormatAntigravity, env)
	if out.Err != nil {
		t.Fatalf("translate: %v", out.Err)
	}
	auth := &cliproxyauth.Auth{ID: "auth1", Metadata: map[string]any{"project_id": "project-redacted"}}
	exec := &AntigravityExecutor{cfg: cfg}
	sel := cliproxyauth.AntigravityModelSelection{ID: model, MaxOutputTokens: maxOutput}
	ctx := context.WithValue(context.Background(), antigravityRequestOptionsContextKey{}, antigravityRequestOptions{})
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
