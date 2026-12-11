package openai

import (
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/gorilla/websocket"
)

// No model frame may be sent before the engine acknowledges the strict protocol.
// Stock servers legitimately upgrade without selecting it; they are not eligible.
func TestNativeResponsesNegotiationRequiresSelectedIdentity(t *testing.T) {
	router := gin.New()
	h := &OpenAIResponsesAPIHandler{}
	router.GET("/v1/responses", h.ResponsesWebsocket)
	server := httptest.NewServer(router)
	defer server.Close()
	dialer := websocket.Dialer{Subprotocols: []string{"responses.native.v1"}}
	ws, resp, err := dialer.Dial("ws"+strings.TrimPrefix(server.URL, "http")+"/v1/responses", nil)
	if ws != nil {
		_ = ws.Close()
	}
	if err == nil || resp == nil || resp.StatusCode != 400 {
		t.Fatal("strict upgrade without selected identity must be refused before any model frame")
	}
}
