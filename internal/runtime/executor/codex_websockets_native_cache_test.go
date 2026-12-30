package executor

import (
	"context"
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	cliproxysession "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/session"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

// A new connection, a continuation on it and an HTTP request of one conversation share one prompt
// cache key. With a key per connection the provider found nothing of the conversation after a pause.
func TestNativeResponsesSharePromptCacheKeyWithHTTP(t *testing.T) {
	const seed = `{"instructions":"Help.","input":[{"role":"user","content":[{"type":"input_text","text":"remember violet"}]}]}`
	const longer = `{"instructions":"Help.","input":[{"role":"user","content":[{"type":"input_text","text":"remember violet"}]},{"role":"assistant","content":[{"type":"output_text","text":"ok"}]},{"role":"user","content":[{"type":"input_text","text":"which?"}]}]}`
	const delta = `{"instructions":"Help.","previous_response_id":"resp_1","input":[{"role":"user","content":[{"type":"input_text","text":"which?"}]}]}`
	const keyed = `{"prompt_cache_key":"mine","instructions":"Help.","input":[{"role":"user","content":[{"type":"input_text","text":"remember violet"}]}]}`
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	c.Set("userApiKey", "caller-token")
	base := context.WithValue(context.Background(), "gin", c)
	format := sdktranslator.FormatOpenAIResponse

	overHTTP := func(body string) string {
		t.Helper()
		req := cliproxyexecutor.Request{Payload: []byte(body)}
		opts := cliproxyexecutor.Options{SourceFormat: format, Metadata: map[string]any{
			cliproxyexecutor.CallerScopeMetadataKey: cliproxysession.CallerScope("caller-token")}}
		req, _ = cliproxysession.Enrich(req, opts)
		id, err := codexPromptCacheID(base, format, req, nil, nil)
		if err != nil || id == "" {
			t.Fatalf("HTTP key %q: %v", id, err)
		}
		return id
	}
	native := func(connection string, turn *cliproxyexecutor.NativeTurn, body string) string {
		t.Helper()
		req := cliproxyexecutor.Request{Payload: []byte(body), Metadata: map[string]any{cliproxyexecutor.ExecutionSessionMetadataKey: connection}}
		id, err := codexPromptCacheID(cliproxyexecutor.WithNativeTurn(base, turn), format, req, nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		return id
	}

	want := overHTTP(seed)
	if got := overHTTP(longer); got != want {
		t.Fatalf("HTTP itself changed its key: %q, %q", got, want)
	}
	first := cliproxyexecutor.NewNativeTurn("index", "", "one", nil)
	if got := native("connection-1", first, seed); got != want {
		t.Fatalf("first connection: %q, HTTP %q", got, want)
	}
	if got := native("connection-1", cliproxyexecutor.NewNativeTurn("index", "resp_1", "two", first), delta); got != want {
		t.Fatalf("continuation: %q, HTTP %q", got, want)
	}
	if got := native("connection-2", cliproxyexecutor.NewNativeTurn("index", "", "three", nil), longer); got != want {
		t.Fatalf("second connection: %q, HTTP %q", got, want)
	}
	if got := native("connection-3", cliproxyexecutor.NewNativeTurn("index", "", "four", nil), keyed); got != "mine" {
		t.Fatalf("the caller's own key became %q", got)
	}
}
