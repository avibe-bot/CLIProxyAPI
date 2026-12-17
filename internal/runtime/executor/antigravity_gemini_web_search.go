package executor

import (
	"strings"

	"github.com/MoeForge/moego/ojson"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/thinking"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

// Official Antigravity CLI 1.5.32 search execution request (captured 2026-12-17).
const antigravityOfficialWebSearchSystemInstruction = "You are a search engine bot. You will be given a query from a user. Your task is to search the web for relevant information that will help the user. You MUST perform a web search. Do not respond or interact with the user, please respond as if they typed the query into a search bar."

// buildAntigravityOfficialGeminiWebSearchRequest recognizes a pure Google Search
// Gemini request (only a googleSearch tool, no function declarations) and
// rewrites it into the official Antigravity CLI web_search request shape. It
// runs before the agent envelope and AGY content profile, so a search-only
// request carries none of the custom-agent fields and no AGY built-in tools.
func buildAntigravityOfficialGeminiWebSearchRequest(payload []byte) ([]byte, bool) {
	if len(payload) == 0 {
		return nil, false
	}
	doc := ojson.NewDoc(payload)
	if reqType := doc.Get("requestType"); reqType.Exists() {
		value := strings.TrimSpace(reqType.String())
		if value != "" {
			return nil, false
		}
	}
	tools := doc.Get("request.tools")
	if !tools.IsArray() || len(tools.Array()) == 0 {
		return nil, false
	}
	for _, tool := range tools.Array() {
		if !tool.IsObject() {
			return nil, false
		}
		if tool.Get("functionDeclarations").Exists() || tool.Get("function_declarations").Exists() {
			return nil, false
		}
		keys := tool.Map()
		if len(keys) != 1 {
			return nil, false
		}
		search, camel := keys["googleSearch"]
		if !camel {
			search, camel = keys["google_search"]
		}
		if !camel || !search.IsObject() || len(search.Map()) != 0 {
			return nil, false
		}
	}
	query, ok := antigravityPureSearchQueryDoc(doc)
	if !ok {
		return nil, false
	}
	model := strings.TrimSpace(doc.Get("model").String())
	out := ojson.NewDocString(`{"project":"","request":{"contents":[{"role":"user","parts":[{"text":""}]}],"systemInstruction":{"role":"user","parts":[{"text":""}]},"tools":[{"googleSearch":{"enhancedContent":{"imageSearch":{"maxResultCount":5}}}}],"generationConfig":{"candidateCount":1}},"model":"","requestType":"web_search"}`)
	if model != "" {
		_ = out.Set("model", model)
	}
	_ = out.Set("request.contents.0.parts.0.text", query)
	_ = out.Set("request.systemInstruction.parts.0.text", antigravityOfficialWebSearchSystemInstruction)
	return out.Bytes(), true
}

func applyAntigravityOfficialWebSearchRequest(doc *ojson.Doc) (*ojson.Doc, bool) {
	if doc == nil {
		return doc, false
	}
	payload, ok := buildAntigravityOfficialGeminiWebSearchRequest(doc.Bytes())
	if !ok {
		return doc, false
	}
	return ojson.NewDoc(payload), true
}

func antigravityPureSearchQueryDoc(doc *ojson.Doc) (string, bool) {
	contents := doc.Get("request.contents")
	if !contents.IsArray() || len(contents.Array()) != 1 {
		return "", false
	}
	content := contents.Array()[0]
	if !content.IsObject() || content.Get("role").String() != "user" {
		return "", false
	}
	parts := content.Get("parts")
	if !parts.IsArray() || len(parts.Array()) != 1 {
		return "", false
	}
	part := parts.Array()[0]
	if !part.IsObject() {
		return "", false
	}
	partKeys := part.Map()
	if len(partKeys) != 1 {
		return "", false
	}
	text := part.Get("text")
	if text.Type != ojson.String || strings.TrimSpace(text.String()) == "" {
		return "", false
	}
	return text.String(), true
}

func antigravityGeminiSourceHasSafetySettings(payload []byte) bool {
	if len(payload) == 0 {
		return false
	}
	return ojson.GetBytesNoCopy(payload, "safetySettings").Exists() ||
		ojson.GetBytesNoCopy(payload, "request.safetySettings").Exists() ||
		ojson.GetBytesNoCopy(payload, "request.safety_settings").Exists()
}

// antigravityGeminiModelSearchCapable reports whether the selected credential's
// own catalog lists modelID for web search. A missing catalog or an unlisted
// model stays on the legacy path: convert only what the account says can search.
func antigravityGeminiModelSearchCapable(credential *cliproxyauth.Auth, modelID string) bool {
	if credential == nil || strings.TrimSpace(credential.ID) == "" {
		return false
	}
	normalized := strings.TrimSpace(thinking.ParseSuffix(strings.TrimSpace(modelID)).ModelName)
	if normalized == "" {
		return false
	}
	models := registry.GetGlobalRegistry().GetModelsForClient(credential.ID)
	if len(models) == 0 {
		return false
	}
	for _, model := range models {
		if model == nil || !antigravityWebSearchModelAllowed(model) {
			continue
		}
		for _, candidate := range []string{
			model.ID, model.SourceModelID, model.OAuthAliasSource, model.MetadataModelID,
			antigravityWebSearchCapabilityModelID(model),
		} {
			if strings.EqualFold(strings.TrimSpace(candidate), normalized) {
				return true
			}
		}
	}
	return false
}
