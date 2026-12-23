package executor

import (
	"context"
	"strings"
	"testing"

	"github.com/MoeForge/moego/ojson"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

// TestAntigravityWebSearchPlainFunctionToolNotRewritten proves that a request
// whose only tool is a plain function named "web_search" (what Avibe sends when
// the Information cocoon's web hook is on) never triggers the native web-search
// envelope: it stays a function declaration, gets no googleSearch tool, and
// does not switch to the account web-search model. No provider or credential is
// used; only translation plus the executor's request preparation.
func TestAntigravityWebSearchPlainFunctionToolNotRewritten(t *testing.T) {
	reg := registry.GetGlobalRegistry()
	reg.RegisterClient("ag-plain-fn-websearch", "antigravity", []*registry.ModelInfo{
		{ID: "gemini-4-neon"},
		{ID: "gemini-3.5-flash-lite", SupportsWebSearch: true},
	})
	t.Cleanup(func() { reg.UnregisterClient("ag-plain-fn-websearch") })

	exec := &AntigravityExecutor{cfg: &config.Config{}}
	auth := newIssue7881TestAuth("ag-plain-fn-websearch")

	cases := []struct {
		name   string
		format sdktranslator.Format
		body   string
	}{
		{
			name:   "gemini_functionDeclarations",
			format: sdktranslator.FormatGemini,
			body:   `{"contents":[{"role":"user","parts":[{"text":"search the web for avibe"}]}],"tools":[{"functionDeclarations":[{"name":"web_search","description":"Search the web","parameters":{"type":"object","properties":{"query":{"type":"string"}},"required":["query"]}}]}]}`,
		},
		{
			name:   "claude_function",
			format: sdktranslator.FormatClaude,
			body:   `{"model":"gemini-4-neon","max_tokens":256,"messages":[{"role":"user","content":"search the web for avibe"}],"tools":[{"name":"web_search","description":"Search the web","input_schema":{"type":"object","properties":{"query":{"type":"string"}},"required":["query"]}}]}`,
		},
		{
			name:   "openai_chat_function",
			format: sdktranslator.FormatOpenAI,
			body:   `{"model":"gemini-4-neon","messages":[{"role":"user","content":"search the web for avibe"}],"tools":[{"type":"function","function":{"name":"web_search","description":"Search the web","parameters":{"type":"object","properties":{"query":{"type":"string"}},"required":["query"]}}}]}`,
		},
		{
			name:   "openai_responses_function",
			format: sdktranslator.FormatOpenAIResponse,
			body:   `{"model":"gemini-4-neon","input":"search the web for avibe","tools":[{"type":"function","name":"web_search","description":"Search the web","parameters":{"type":"object","properties":{"query":{"type":"string"}},"required":["query"]}}]}`,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req := cliproxyexecutor.Request{Model: "gemini-4-neon", Payload: []byte(tc.body)}
			opts := cliproxyexecutor.Options{SourceFormat: tc.format, ResponseFormat: tc.format}
			prepared, errPrepare := exec.prepareAntigravityRequest(context.Background(), auth, req, opts, "gemini-4-neon", false, false)
			if errPrepare != nil {
				t.Fatalf("prepareAntigravityRequest error: %v", errPrepare)
			}
			if prepared.model.ID != "gemini-4-neon" {
				t.Fatalf("prepared model = %q, want gemini-4-neon (no web-search model switch)", prepared.model.ID)
			}
			raw := string(prepared.translated)
			doc := ojson.NewDoc([]byte(raw))
			if got := doc.Get("requestType").String(); got == "web_search" {
				t.Fatalf("requestType = %q, payload must stay an ordinary request: %s", got, raw)
			}
			if got := doc.Get("model").String(); got != "gemini-4-neon" {
				t.Fatalf("payload model = %q, want gemini-4-neon: %s", got, raw)
			}
			if strings.Contains(raw, "googleSearch") {
				t.Fatalf("payload gained a googleSearch tool: %s", raw)
			}
			if strings.Contains(raw, `"type":"web_search"`) || strings.Contains(raw, `"web_search_preview"`) {
				t.Fatalf("payload gained a hosted web_search tool: %s", raw)
			}
			if !strings.Contains(raw, `"web_search"`) {
				t.Fatalf("plain function web_search was dropped: %s", raw)
			}
		})
	}
}
