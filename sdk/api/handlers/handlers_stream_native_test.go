package handlers

import (
	"context"
	"net/http"
	"testing"

	coreexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
)

// Even a valid plugin route is not a native write boundary. Refuse before inspecting
// or invoking a plugin, rather than interpreting the missing receipt after dispatch.
func TestNativeResponsesRefusesPluginDispatch(t *testing.T) {
	ctx := coreexecutor.WithNativeTurn(context.Background(), coreexecutor.NewNativeTurn("test", "", "event", nil))
	data, _, errs := (&BaseAPIHandler{}).streamWithPluginExecutor(ctx, "openai-response", "openai-response", "test", "test", nil, "", "fixture", modelExecutionOptions{})
	if data != nil {
		t.Fatal("unexpected stream")
	}
	e := <-errs
	if e == nil || e.StatusCode != http.StatusConflict {
		t.Fatal("strict route must refuse before plugin host lookup")
	}
}
