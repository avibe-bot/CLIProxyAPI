package executor

import (
	"strings"

	"github.com/MoeForge/moego/ojson"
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
		_, camel := keys["googleSearch"]
		_, snake := keys["google_search"]
		if !camel && !snake {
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
	if !contents.IsArray() {
		return "", false
	}
	for _, content := range contents.Array() {
		parts := content.Get("parts")
		if !parts.IsArray() {
			continue
		}
		for _, part := range parts.Array() {
			text := part.Get("text")
			if text.Type == ojson.String {
				return text.String(), true
			}
		}
	}
	return "", false
}
