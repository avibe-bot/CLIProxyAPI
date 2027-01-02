package executor

import (
	"compress/gzip"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

// Every road to a custom address compresses, and the address reads what the caller said.
func TestExecutorsCompressForCustomAddresses(t *testing.T) {
	said := strings.Repeat("what the caller said, over and over. ", 2000)
	claude := `{"model":"m","max_tokens":16,"messages":[{"role":"user","content":"` + said + `"}]}`
	responses := `{"model":"m","input":[{"type":"message","role":"user","content":[{"type":"input_text","text":"` + said + `"}]}]}`
	chat := `{"model":"m","messages":[{"role":"user","content":"` + said + `"}]}`
	type exec interface {
		cliproxyauth.ProviderExecutor
	}
	for _, test := range []struct {
		name, payload string
		executor      exec
		format        sdktranslator.Format
		path          string
	}{
		{"claude", claude, NewClaudeExecutor(&config.Config{}), sdktranslator.FromString("claude"), "/v1/messages"},
		{"responses", responses, NewCodexExecutor(&config.Config{}), sdktranslator.FromString("openai-response"), "/responses"},
		{"chat", chat, NewOpenAICompatExecutor("compat", &config.Config{}), sdktranslator.FromString("openai"), "/chat/completions"},
	} {
		for _, stream := range []bool{false, true} {
			for _, marked := range []string{"true", ""} {
				t.Run(test.name+map[bool]string{true: " stream"}[stream]+map[string]string{"true": " marked"}[marked], func(t *testing.T) {
					var encoding, path, got string
					server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
						encoding, path = r.Header.Get("Content-Encoding"), r.URL.Path
						var body io.Reader = r.Body
						if encoding == "gzip" {
							reader, err := gzip.NewReader(r.Body)
							if err != nil {
								t.Errorf("not gzip: %v", err)
								return
							}
							body = reader
						}
						raw, _ := io.ReadAll(body)
						got = string(raw)
						w.WriteHeader(http.StatusTeapot)
					}))
					defer server.Close()
					auth := &cliproxyauth.Auth{ID: "a", Attributes: map[string]string{
						"api_key": "k", "base_url": server.URL, cliproxyauth.AttributeGzipRequests: marked,
					}}
					req := cliproxyexecutor.Request{Model: "m", Payload: []byte(test.payload)}
					opts := cliproxyexecutor.Options{SourceFormat: test.format, Stream: stream}
					if stream {
						_, _ = test.executor.ExecuteStream(t.Context(), auth, req, opts)
					} else {
						_, _ = test.executor.Execute(t.Context(), auth, req, opts)
					}
					want := map[string]string{"true": "gzip"}[marked]
					if encoding != want || !strings.HasSuffix(path, test.path) || !strings.Contains(got, said) {
						t.Fatalf("encoding %q want %q, path %q, body of %d bytes holds it: %t", encoding, want, path, len(got), strings.Contains(got, said))
					}
				})
			}
		}
	}
}
