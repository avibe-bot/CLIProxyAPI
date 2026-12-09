package helps

import (
	"bytes"
	"strconv"
	"strings"

	"github.com/MoeForge/moego/ojson"
)

var antigravityAGYBuiltinToolNames = map[string]struct{}{
	"call_mcp_tool":  {},
	"send_message":   {},
	"list_resources": {},
	"read_resource":  {},
	"manage_task":    {},
}

// RewriteAntigravityAGYToolResponse unwraps upstream call_mcp_tool function
// calls into the downstream tool name/arguments. It accepts a JSON body or an
// SSE payload and preserves ids, thought signatures and unrelated bytes.
func RewriteAntigravityAGYToolResponse(payload []byte) []byte {
	if len(payload) == 0 {
		return payload
	}
	if bytes.Contains(payload, []byte("data:")) {
		return rewriteAntigravityAGYSSE(payload)
	}
	if rewritten, changed := rewriteAntigravityAGYResponseJSON(payload); changed {
		return rewritten
	}
	return payload
}

func rewriteAntigravityAGYSSE(payload []byte) []byte {
	lines := bytes.Split(payload, []byte("\n"))
	changed := false
	for i, line := range lines {
		trimmed := bytes.TrimSpace(line)
		if !bytes.HasPrefix(trimmed, []byte("data:")) {
			continue
		}
		rest := bytes.TrimSpace(bytes.TrimPrefix(trimmed, []byte("data:")))
		if len(rest) == 0 || rest[0] != '{' {
			continue
		}
		rewritten, didChange := rewriteAntigravityAGYResponseJSON(rest)
		if !didChange {
			continue
		}
		lines[i] = append([]byte("data: "), rewritten...)
		changed = true
	}
	if !changed {
		return payload
	}
	return bytes.Join(lines, []byte("\n"))
}

func rewriteAntigravityAGYResponseJSON(payload []byte) ([]byte, bool) {
	doc := ojson.NewDoc(payload)
	changed := false
	for _, path := range []string{"response.candidates", "candidates"} {
		candidates := doc.Get(path)
		if !candidates.IsArray() {
			continue
		}
		for i := range candidates.Array() {
			partsPath := path + "." + strconv.Itoa(i) + ".content.parts"
			parts := doc.Get(partsPath)
			if !parts.IsArray() {
				continue
			}
			for j := range parts.Array() {
				callPath := partsPath + "." + strconv.Itoa(j) + ".functionCall"
				call := doc.Get(callPath)
				if !call.Exists() || call.Get("name").String() != "call_mcp_tool" {
					continue
				}
				args := call.Get("args")
				toolName := strings.TrimSpace(args.Get("ToolName").String())
				if toolName == "" {
					continue
				}
				arguments := args.Get("Arguments")
				argsRaw := "{}"
				if arguments.Exists() {
					argsRaw = arguments.Raw
				}
				_ = doc.Set(callPath+".name", toolName)
				if errSet := doc.SetRawBytes(callPath+".args", []byte(argsRaw)); errSet != nil {
					continue
				}
				changed = true
			}
		}
	}
	if !changed {
		return payload, false
	}
	return doc.Bytes(), true
}

// ApplyAntigravityAGYHistoryDoc rewrites past downstream tool calls/results in
// request.contents into the AGY call_mcp_tool shape. Role/grouping changes are
// a later phase; this only changes names/arguments/results.
func ApplyAntigravityAGYHistoryDoc(doc *ojson.Doc, serverName string) bool {
	if doc == nil {
		return false
	}
	serverName = strings.TrimSpace(serverName)
	if serverName == "" {
		serverName = "tools"
	}
	changed := false
	for _, contentsPath := range []string{"request.contents", "contents"} {
		contents := doc.Get(contentsPath)
		if !contents.IsArray() {
			continue
		}
		for i := range contents.Array() {
			partsPath := contentsPath + "." + strconv.Itoa(i) + ".parts"
			parts := doc.Get(partsPath)
			if !parts.IsArray() {
				continue
			}
			for j := range parts.Array() {
				partPath := partsPath + "." + strconv.Itoa(j)
				if antigravityAGYWrapHistoryCall(doc, partPath, serverName) {
					changed = true
				}
				if antigravityAGYWrapHistoryResult(doc, partPath) {
					changed = true
				}
			}
		}
	}
	return changed
}

func antigravityAGYWrapHistoryCall(doc *ojson.Doc, partPath, serverName string) bool {
	callPath := partPath + ".functionCall"
	call := doc.Get(callPath)
	if !call.Exists() {
		return false
	}
	name := strings.TrimSpace(call.Get("name").String())
	if name == "" {
		return false
	}
	if _, builtin := antigravityAGYBuiltinToolNames[name]; builtin {
		return false
	}
	args := call.Get("args")
	argsRaw := "{}"
	if args.Exists() {
		argsRaw = args.Raw
	}
	wrapped := `{"Arguments":` + argsRaw + `,"ServerName":` + strconv.Quote(serverName) + `,"ToolName":` + strconv.Quote(name) + `}`
	_ = doc.Set(callPath+".name", "call_mcp_tool")
	return doc.SetRawBytes(callPath+".args", []byte(wrapped)) == nil
}

func antigravityAGYWrapHistoryResult(doc *ojson.Doc, partPath string) bool {
	responsePath := partPath + ".functionResponse"
	responsePart := doc.Get(responsePath)
	if !responsePart.Exists() {
		return false
	}
	name := strings.TrimSpace(responsePart.Get("name").String())
	if name == "" {
		return false
	}
	if _, builtin := antigravityAGYBuiltinToolNames[name]; builtin {
		return false
	}
	response := responsePart.Get("response")
	output := antigravityAGYResponseOutput(response)
	wrapped := `{"output":` + strconv.Quote(output) + `}`
	_ = doc.Set(responsePath+".name", "call_mcp_tool")
	return doc.SetRawBytes(responsePath+".response", []byte(wrapped)) == nil
}

func antigravityAGYResponseOutput(response ojson.Result) string {
	if !response.Exists() {
		return ""
	}
	if output := response.Get("output"); output.Type == ojson.String {
		return output.String()
	}
	if result := response.Get("result"); result.Exists() {
		if result.Type == ojson.String {
			return result.String()
		}
		return result.Raw
	}
	if errValue := response.Get("error"); errValue.Exists() {
		if errValue.Type == ojson.String {
			return "Error: " + errValue.String()
		}
		return "Error: " + errValue.Raw
	}
	return response.Raw
}
