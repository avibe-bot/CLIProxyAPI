package executor

import (
	"encoding/json"
	"strings"

	"github.com/MoeForge/moego/ojson"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/thinking"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

// Official Antigravity CLI 1.5.32 search execution request (captured 2026-12-17).
const antigravityOfficialWebSearchSystemInstruction = "You are a search engine bot. You will be given a query from a user. Your task is to search the web for relevant information that will help the user. You MUST perform a web search. Do not respond or interact with the user, please respond as if they typed the query into a search bar."

// antigravityGeminiHostedExecutorSearchQuery recognizes exactly the request
// Avibe's hosted_executor.executor_request builds for a web_search call:
// one system prompt, one plain user query, googleSearch only, and the
// executor's own maxOutputTokens generation parameter. Anything else stays on
// the legacy path.
func antigravityGeminiHostedExecutorSearchQuery(payload []byte) (string, bool) {
	var root map[string]json.RawMessage
	if err := json.Unmarshal(payload, &root); err != nil || len(root) != 4 {
		return "", false
	}
	sysRaw, okSys := root["systemInstruction"]
	contentsRaw, okContents := root["contents"]
	toolsRaw, okTools := root["tools"]
	genRaw, okGen := root["generationConfig"]
	if !okSys || !okContents || !okTools || !okGen {
		return "", false
	}
	var sys map[string]json.RawMessage
	if err := json.Unmarshal(sysRaw, &sys); err != nil || len(sys) != 1 {
		return "", false
	}
	partsRaw, okParts := sys["parts"]
	if !okParts {
		return "", false
	}
	if _, _, ok := antigravitySingleTextPart(partsRaw, true); !ok {
		return "", false
	}
	var contents []map[string]json.RawMessage
	if err := json.Unmarshal(contentsRaw, &contents); err != nil || len(contents) != 1 {
		return "", false
	}
	content := contents[0]
	if len(content) != 2 {
		return "", false
	}
	roleRaw, okRole := content["role"]
	contentPartsRaw, okContentParts := content["parts"]
	if !okRole || !okContentParts {
		return "", false
	}
	var role string
	if err := json.Unmarshal(roleRaw, &role); err != nil || role != "user" {
		return "", false
	}
	query, _, ok := antigravitySingleTextPart(contentPartsRaw, false)
	if !ok {
		return "", false
	}
	var tools []map[string]json.RawMessage
	if err := json.Unmarshal(toolsRaw, &tools); err != nil || len(tools) != 1 || len(tools[0]) != 1 {
		return "", false
	}
	searchRaw, okSearch := tools[0]["googleSearch"]
	if !okSearch {
		return "", false
	}
	var search map[string]json.RawMessage
	if err := json.Unmarshal(searchRaw, &search); err != nil || len(search) != 0 {
		return "", false
	}
	var generation map[string]json.RawMessage
	if err := json.Unmarshal(genRaw, &generation); err != nil || len(generation) != 1 {
		return "", false
	}
	maxOutRaw, okMax := generation["maxOutputTokens"]
	if !okMax {
		return "", false
	}
	var maxOut json.Number
	if err := json.Unmarshal(maxOutRaw, &maxOut); err != nil {
		return "", false
	}
	if value, err := maxOut.Int64(); err != nil || value <= 0 {
		return "", false
	}
	return query, true
}

func antigravitySingleTextPart(raw json.RawMessage, allowEmpty bool) (string, bool, bool) {
	var parts []map[string]json.RawMessage
	if err := json.Unmarshal(raw, &parts); err != nil || len(parts) != 1 || len(parts[0]) != 1 {
		return "", false, false
	}
	textRaw, okText := parts[0]["text"]
	if !okText {
		return "", false, false
	}
	var text string
	if err := json.Unmarshal(textRaw, &text); err != nil {
		return "", false, false
	}
	if !allowEmpty && strings.TrimSpace(text) == "" {
		return "", false, false
	}
	return text, true, true
}

func buildAntigravityOfficialWebSearchRequest(model, query string) []byte {
	out := ojson.NewDocString(`{"project":"","request":{"contents":[{"role":"user","parts":[{"text":""}]}],"systemInstruction":{"role":"user","parts":[{"text":""}]},"tools":[{"googleSearch":{"enhancedContent":{"imageSearch":{"maxResultCount":5}}}}],"generationConfig":{"candidateCount":1}},"model":"","requestType":"web_search"}`)
	if model != "" {
		_ = out.Set("model", model)
	}
	_ = out.Set("request.contents.0.parts.0.text", query)
	_ = out.Set("request.systemInstruction.parts.0.text", antigravityOfficialWebSearchSystemInstruction)
	return out.Bytes()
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
