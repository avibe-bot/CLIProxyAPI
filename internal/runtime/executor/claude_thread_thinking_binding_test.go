package executor

import (
	"context"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/MoeForge/moego/ojson"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor/helps"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

func TestClaudeThreadPreservedThinkingBindingUsesModelAndThinkingType(t *testing.T) {
	models := []struct {
		name      string
		preserved bool
		enabled   bool
	}{
		{name: "claude-opus-5-5", preserved: true, enabled: true},
		{name: "claude-sonnet-5-5", preserved: true},
		{name: "claude-opus-5-6", preserved: true},
		{name: "claude-sonnet-5-6", preserved: true},
		{name: "claude-haiku-5-5", preserved: true},
		{name: "claude-fable-5-1", preserved: true, enabled: true},
		{name: "claude-fable-5-2", preserved: true, enabled: true},
		{name: "anthropic/claude-opus-5-6-20261221", preserved: true},
		{name: "claude-sonnet-5-6[1m]", preserved: true},
		{name: "claude-opus-5-6[1m]", preserved: true},
		{name: "claude-opus-4-8"},
		{name: "claude-sonnet-5"},
		{name: "claude-sonnet-4-6"},
	}
	thinkingCases := []struct {
		name       string
		thinking   string
		wantSet    bool
		wantType   string
		acceptsAny bool
	}{
		{name: "absent", wantSet: true, wantType: "adaptive", acceptsAny: true},
		{name: "adaptive", thinking: `{"type":"adaptive"}`, wantSet: true, wantType: "adaptive", acceptsAny: true},
		{name: "enabled", thinking: `{"type":"enabled","budget_tokens":2048}`, wantType: "enabled"},
		{name: "disabled", thinking: `{"type":"disabled"}`, wantType: "disabled"},
		{name: "between_tools", thinking: `{"type":"between_tools"}`, wantType: "between_tools"},
	}
	for _, model := range models {
		for _, tc := range thinkingCases {
			for _, thread := range []string{`{"type":"create"}`, `{"type":"continue","previous_message_id":"msg_prev"}`} {
				body := `{"model":"` + model.name + `",` + `"thread":` + thread + `,` + `"messages":[{"role":"user","content":[{"type":"text","text":"question"}]}]`
				if tc.thinking != "" {
					body += `,"thinking":` + tc.thinking
				}
				body += `}`
				doc := ojson.NewDocString(body)
				got := applyClaudePreservedThinkingBindingDoc(doc, true)
				wantBinding := model.preserved && (tc.acceptsAny || (tc.name == "enabled" && model.enabled))
				if got != wantBinding {
					t.Fatalf("model=%s thinking=%s thread=%s: apply = %t, want %t; body=%s", model.name, tc.name, thread, got, wantBinding, doc.String())
				}
				binding := doc.Get("thinking.block_binding.prefix_mismatch_behavior").String()
				if wantBinding {
					if binding != "drop_block" {
						t.Fatalf("model=%s thinking=%s: binding = %q, want drop_block; body=%s", model.name, tc.name, binding, doc.String())
					}
					if gotType := doc.Get("thinking.type").String(); gotType != tc.wantType {
						t.Fatalf("model=%s thinking=%s: thinking.type = %q, want %q; body=%s", model.name, tc.name, gotType, tc.wantType, doc.String())
					}
				} else if doc.Get("thinking.block_binding").Exists() {
					t.Fatalf("model=%s thinking=%s thread=%s: unexpected block_binding; body=%s", model.name, tc.name, thread, doc.String())
				}
			}
		}
	}
}

func TestClaudeThreadPreservedThinkingBindingCreateContinueMatch(t *testing.T) {
	for _, tc := range []struct {
		name     string
		thinking string
	}{
		{name: "absent"},
		{name: "adaptive", thinking: `"thinking":{"type":"adaptive"},`},
	} {
		for _, model := range []string{"claude-opus-5-6", "claude-sonnet-5-6", "claude-opus-5-5"} {
			create := ojson.NewDocString(`{"model":"` + model + `",` + tc.thinking + `"thread":{"type":"create"},"messages":[{"role":"user","content":[{"type":"text","text":"first"}]}]}`)
			cont := ojson.NewDocString(`{"model":"` + model + `",` + tc.thinking + `"thread":{"type":"continue","previous_message_id":"msg_prev"},"messages":[{"role":"user","content":[{"type":"text","text":"second"}]}]}`)
			applyClaudePreservedThinkingBindingDoc(create, true)
			applyClaudePreservedThinkingBindingDoc(cont, true)
			createThinking := create.Get("thinking").Raw
			contThinking := cont.Get("thinking").Raw
			if createThinking != contThinking {
				t.Fatalf("model=%s thinking=%s: create thinking=%s continue thinking=%s", model, tc.name, createThinking, contThinking)
			}
			if create.Get("thinking.block_binding.prefix_mismatch_behavior").String() != "drop_block" {
				t.Fatalf("model=%s thinking=%s: thread binding missing; body=%s", model, tc.name, create.String())
			}
		}
	}
}

func TestClaudeThreadPreservedThinkingBindingKeepsGuards(t *testing.T) {
	forced := ojson.NewDocString(`{"model":"claude-opus-5-5","thread":{"type":"create"},"thinking":{"type":"adaptive"},"tool_choice":{"type":"any"},"messages":[{"role":"user","content":"hi"}]}`)
	if applyClaudePreservedThinkingBindingDoc(forced, true) {
		t.Fatal("forced tool choice must not gain block_binding")
	}
	if forced.Get("thinking.block_binding").Exists() {
		t.Fatalf("forced tool choice gained block_binding: %s", forced.String())
	}

	forcedAbsent := ojson.NewDocString(`{"model":"claude-opus-5-5","thread":{"type":"create"},"tool_choice":{"type":"tool","name":"lookup"},"messages":[{"role":"user","content":"hi"}]}`)
	if applyClaudePreservedThinkingBindingDoc(forcedAbsent, true) {
		t.Fatal("forced tool choice with omitted thinking must not gain block_binding")
	}
	if forcedAbsent.Get("thinking").Exists() {
		t.Fatalf("forced tool choice with omitted thinking synthesized thinking: %s", forcedAbsent.String())
	}

	callerBinding := ojson.NewDocString(`{"model":"claude-opus-5-6","thread":{"type":"create"},"thinking":{"type":"adaptive","block_binding":{"prefix_mismatch_behavior":"error"}},"messages":[{"role":"user","content":"hi"}]}`)
	if applyClaudePreservedThinkingBindingDoc(callerBinding, true) {
		t.Fatal("caller block_binding must not be overwritten")
	}
	if got := callerBinding.Get("thinking.block_binding.prefix_mismatch_behavior").String(); got != "error" {
		t.Fatalf("caller block_binding = %q, want error", got)
	}

	for _, model := range []string{"claude-opus-5-6", "claude-sonnet-5-5"} {
		signed := ojson.NewDocString(`{"model":"` + model + `","thinking":{"type":"adaptive"},"messages":[{"role":"user","content":"hi"},{"role":"assistant","content":[{"type":"thinking","thinking":"earlier","signature":"` + preservedThinkingTestSignature + `"}]},{"role":"user","content":"continue"}]}`)
		if !applyClaudePreservedThinkingBindingDoc(signed, true) {
			t.Fatalf("model=%s: signed history outside a thread should still gain block_binding", model)
		}
		if got := signed.Get("thinking.block_binding.prefix_mismatch_behavior").String(); got != "drop_block" {
			t.Fatalf("model=%s: signed history binding = %q", model, got)
		}
	}
}

func TestClaudeExecutorThreadThinkingBindingMatchesOnCreateAndContinue(t *testing.T) {
	for _, tc := range []struct {
		name     string
		thinking string
		signed   bool
	}{
		{name: "absent"},
		{name: "adaptive", thinking: `"thinking":{"type":"adaptive"},`},
		{name: "adaptive_signed_history", thinking: `"thinking":{"type":"adaptive"},`, signed: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var sentBodies [][]byte
			var sentHeaders []http.Header
			transport := roundTripperFunc(func(req *http.Request) (*http.Response, error) {
				body, errRead := io.ReadAll(req.Body)
				if errRead != nil {
					t.Fatal(errRead)
				}
				sentBodies = append(sentBodies, body)
				sentHeaders = append(sentHeaders, req.Header.Clone())
				return claudeThreadTestResponse(req, http.StatusOK, "application/json", claudeThreadTestMessage("msg_thread_1")), nil
			})
			ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", http.RoundTripper(transport))
			executor := NewClaudeExecutor(&config.Config{})
			auth := &cliproxyauth.Auth{ID: t.Name(), Attributes: map[string]string{"api_key": "key-thread-thinking"}}
			opts := cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatClaude, Headers: http.Header{"Anthropic-Beta": []string{"message-threads-2026-08-12"}}}
			createMessages := `[{"role":"user","content":"first"}]`
			if tc.signed {
				createMessages = `[{"role":"user","content":"hi"},{"role":"assistant","content":[{"type":"thinking","thinking":"earlier","signature":"` + preservedThinkingTestSignature + `"},{"type":"text","text":"answer"}]},{"role":"user","content":"first"}]`
			}
			create := cliproxyexecutor.Request{Model: "claude-opus-5-6", Payload: []byte(`{"model":"claude-opus-5-6","max_tokens":64,` + tc.thinking + `"thread":{"type":"create"},"messages":` + createMessages + `}`)}
			if _, errExecute := executor.Execute(ctx, auth, create, opts); errExecute != nil {
				t.Fatalf("create: %v", errExecute)
			}
			cont := cliproxyexecutor.Request{Model: "claude-opus-5-6", Payload: []byte(`{"model":"claude-opus-5-6","max_tokens":64,` + tc.thinking + `"thread":{"type":"continue","previous_message_id":"msg_thread_1"},"messages":[{"role":"user","content":"second"}]}`)}
			if _, errExecute := executor.Execute(ctx, auth, cont, opts); errExecute != nil {
				t.Fatalf("continue: %v", errExecute)
			}
			if len(sentBodies) != 2 {
				t.Fatalf("sent %d requests, want 2", len(sentBodies))
			}
			var createThinking, contThinking string
			var createBetas, contBetas string
			for i, body := range sentBodies {
				binding := ojson.GetBytes(body, "thinking.block_binding.prefix_mismatch_behavior").String()
				if binding != "drop_block" {
					t.Fatalf("request %d thinking.block_binding = %q, want drop_block; body=%s", i, binding, body)
				}
				if got := ojson.GetBytes(body, "thinking.type").String(); got != "adaptive" {
					t.Fatalf("request %d thinking.type = %q, want adaptive; body=%s", i, got, body)
				}
				if i == 0 {
					createThinking = string(ojson.GetBytes(body, "thinking").Raw)
					createBetas = strings.Join(helps.HeaderValuesCaseInsensitive(sentHeaders[i], "Anthropic-Beta"), ",")
				} else {
					contThinking = string(ojson.GetBytes(body, "thinking").Raw)
					contBetas = strings.Join(helps.HeaderValuesCaseInsensitive(sentHeaders[i], "Anthropic-Beta"), ",")
				}
				if !containsHeaderValue(sentHeaders[i], "Anthropic-Beta", "thinking-binding-controls-2026-08-01") {
					t.Fatalf("request %d missing thinking-binding beta: %v", i, helps.HeaderValuesCaseInsensitive(sentHeaders[i], "Anthropic-Beta"))
				}
			}
			if createThinking != contThinking {
				t.Fatalf("create thinking=%s continue thinking=%s", createThinking, contThinking)
			}
			if createBetas != contBetas {
				t.Fatalf("create Anthropic-Beta=%q continue Anthropic-Beta=%q", createBetas, contBetas)
			}
		})
	}
}

func TestClaudeExecutorThreadThinkingBindingSkippedWhenBetaBlocked(t *testing.T) {
	const customBeta = "message-threads-2026-08-12"
	configs := []struct {
		name   string
		cfg    *config.Config
		attrs  map[string]string
		expect bool
	}{
		{
			name: "operator_beta_strip",
			cfg: &config.Config{ClaudeHeaderDefaults: config.ClaudeHeaderDefaults{
				AnthropicBetaStrip: []string{claudeThinkingBindingBeta},
			}},
			attrs: map[string]string{"api_key": "key-thread-strip"},
		},
		{
			name:  "custom_header_override_without_binding",
			attrs: map[string]string{"api_key": "key-thread-custom", "base_url": "https://gateway.example.com", "header:Anthropic-Beta": customBeta},
		},
		{
			name: "operator_beta_strip_uppercase_keeps_binding",
			cfg: &config.Config{ClaudeHeaderDefaults: config.ClaudeHeaderDefaults{
				AnthropicBetaStrip: []string{strings.ToUpper(claudeThinkingBindingBeta)},
			}},
			attrs:  map[string]string{"api_key": "key-thread-strip-upper"},
			expect: true,
		},
		{
			name: "operator_beta_append_restores_binding",
			cfg: &config.Config{ClaudeHeaderDefaults: config.ClaudeHeaderDefaults{
				AnthropicBetaStrip:  []string{claudeThinkingBindingBeta},
				AnthropicBetaAppend: []string{claudeThinkingBindingBeta},
			}},
			attrs:  map[string]string{"api_key": "key-thread-append"},
			expect: true,
		},
	}
	for _, tc := range configs {
		t.Run(tc.name, func(t *testing.T) {
			for _, thinking := range []string{`"thinking":{"type":"adaptive"},`, ``} {
				sub := "adaptive"
				if thinking == "" {
					sub = "absent"
				}
				t.Run(sub, func(t *testing.T) {
					var sentBodies [][]byte
					transport := roundTripperFunc(func(req *http.Request) (*http.Response, error) {
						body, errRead := io.ReadAll(req.Body)
						if errRead != nil {
							t.Fatal(errRead)
						}
						sentBodies = append(sentBodies, body)
						return claudeThreadTestResponse(req, http.StatusOK, "application/json", claudeThreadTestMessage("msg_thread_1")), nil
					})
					ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", http.RoundTripper(transport))
					executor := NewClaudeExecutor(tc.cfg)
					auth := &cliproxyauth.Auth{ID: t.Name(), Attributes: tc.attrs}
					opts := cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatClaude, Headers: http.Header{"Anthropic-Beta": []string{customBeta}}}
					create := cliproxyexecutor.Request{Model: "claude-opus-5-6", Payload: []byte(`{"model":"claude-opus-5-6","max_tokens":64,` + thinking + `"thread":{"type":"create"},"messages":[{"role":"user","content":"first"}]}`)}
					if _, errExecute := executor.Execute(ctx, auth, create, opts); errExecute != nil {
						t.Fatalf("create: %v", errExecute)
					}
					cont := cliproxyexecutor.Request{Model: "claude-opus-5-6", Payload: []byte(`{"model":"claude-opus-5-6","max_tokens":64,` + thinking + `"thread":{"type":"continue","previous_message_id":"msg_thread_1"},"messages":[{"role":"user","content":"second"}]}`)}
					if _, errExecute := executor.Execute(ctx, auth, cont, opts); errExecute != nil {
						t.Fatalf("continue: %v", errExecute)
					}
					if len(sentBodies) != 2 {
						t.Fatalf("sent %d requests, want 2", len(sentBodies))
					}
					for i, body := range sentBodies {
						hasBinding := ojson.GetBytes(body, "thinking.block_binding").Exists()
						if hasBinding != tc.expect {
							t.Fatalf("request %d binding=%t, want %t; body=%s", i, hasBinding, tc.expect, body)
						}
					}
					if string(ojson.GetBytes(sentBodies[0], "thinking").Raw) != string(ojson.GetBytes(sentBodies[1], "thinking").Raw) {
						t.Fatalf("create thinking=%s continue thinking=%s", ojson.GetBytes(sentBodies[0], "thinking").Raw, ojson.GetBytes(sentBodies[1], "thinking").Raw)
					}
				})
			}
		})
	}
}

func containsHeaderValue(headers http.Header, name, want string) bool {
	for _, value := range helps.HeaderValuesCaseInsensitive(headers, name) {
		for _, part := range strings.Split(value, ",") {
			if strings.TrimSpace(part) == want {
				return true
			}
		}
	}
	return false
}
