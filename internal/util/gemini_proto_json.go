package util

import (
	"strconv"
	"strings"

	"github.com/MoeForge/moego/ojson"
)

// Gemini protojson encodes Schema.type as the enum name (OBJECT, STRING) and
// int64 constraints as decimal strings. AGY's cloudcode function declarations
// use that dialect in FunctionDeclaration.parameters; JSON Schema lowercase
// types unmarshall as TYPE_UNSPECIFIED.
//
// Property names are map keys, not proto fields: they stay as the client sent
// them. AGY native tools look PascalCase because those schemas were generated
// from proto messages; MCP argument objects in the same capture keep keys such
// as "path".

var geminiProtoJSONTypeNames = map[string]string{
	"string":  "STRING",
	"number":  "NUMBER",
	"integer": "INTEGER",
	"boolean": "BOOLEAN",
	"array":   "ARRAY",
	"object":  "OBJECT",
	"null":    "NULL",
}

var geminiProtoJSONTypeByNumber = map[int64]string{
	1: "STRING",
	2: "NUMBER",
	3: "INTEGER",
	4: "BOOLEAN",
	5: "ARRAY",
	6: "OBJECT",
	7: "NULL",
}

var geminiProtoJSONInt64Keywords = map[string]struct{}{
	"minLength":     {},
	"maxLength":     {},
	"minItems":      {},
	"maxItems":      {},
	"minProperties": {},
	"maxProperties": {},
}

var geminiProtoJSONLiteralKeys = map[string]struct{}{
	"default":  {},
	"example":  {},
	"examples": {},
	"const":    {},
	"enum":     {},
}

type protoJSONEdit struct {
	offset      int
	end         int
	replacement string
}

// EncodeJSONSchemaAsGeminiProtoJSON rewrites a JSON Schema document into the
// protojson Schema dialect AGY sends on Antigravity Gemini function declarations.
// It is idempotent and preserves key order and surrounding bytes.
func EncodeJSONSchemaAsGeminiProtoJSON(jsonStr string) string {
	root := ojson.Parse(jsonStr)
	if !root.IsObject() {
		return jsonStr
	}
	doc := root.Raw
	root.Index = 0
	var edits []protoJSONEdit
	collectGeminiProtoJSONEdits(doc, root, &edits)
	if len(edits) == 0 {
		return jsonStr
	}
	return applyProtoJSONEdits(doc, edits)
}

func collectGeminiProtoJSONEdits(doc string, node ojson.Result, edits *[]protoJSONEdit) {
	if !node.IsObject() {
		return
	}
	node.ForEach(func(key, val ojson.Result) bool {
		keyStr := key.String()
		if _, literal := geminiProtoJSONLiteralKeys[keyStr]; literal {
			return true
		}
		switch keyStr {
		case "type":
			if repl, ok := geminiProtoJSONTypeReplacement(val); ok {
				appendProtoJSONEdit(doc, val, repl, edits)
			}
		default:
			if _, isInt64 := geminiProtoJSONInt64Keywords[keyStr]; isInt64 {
				if repl, ok := geminiProtoJSONInt64Replacement(val); ok {
					appendProtoJSONEdit(doc, val, repl, edits)
				}
			}
		}
		switch keyStr {
		case "properties", "patternProperties", "dependentSchemas", "dependencies", "$defs", "definitions":
			if val.IsObject() {
				val.ForEach(func(_, propVal ojson.Result) bool {
					collectGeminiProtoJSONEdits(doc, propVal, edits)
					return true
				})
			}
		case "additionalProperties", "additionalItems", "unevaluatedProperties", "unevaluatedItems",
			"if", "then", "else", "not", "contains", "propertyNames", "contentSchema":
			collectGeminiProtoJSONEdits(doc, val, edits)
		case "items":
			if val.IsObject() {
				collectGeminiProtoJSONEdits(doc, val, edits)
			} else if val.IsArray() {
				val.ForEach(func(_, item ojson.Result) bool {
					collectGeminiProtoJSONEdits(doc, item, edits)
					return true
				})
			}
		case "prefixItems", "anyOf", "oneOf", "allOf":
			if val.IsArray() {
				val.ForEach(func(_, item ojson.Result) bool {
					collectGeminiProtoJSONEdits(doc, item, edits)
					return true
				})
			}
		default:
			// Recurse into unknown object values so a wrapped schema
			// document ({"schema": {...}}) still encodes. Literal-value
			// keywords are skipped above and never reach here.
			collectGeminiProtoJSONEdits(doc, val, edits)
		}
		return true
	})
}

func geminiProtoJSONTypeReplacement(val ojson.Result) (string, bool) {
	switch val.Type {
	case ojson.String:
		encoded, ok := geminiProtoJSONTypeNames[strings.ToLower(val.String())]
		if !ok {
			return "", false
		}
		want := `"` + encoded + `"`
		if val.Raw == want {
			return "", false
		}
		return want, true
	case ojson.Number:
		n, err := strconv.ParseInt(val.Raw, 10, 64)
		if err != nil {
			return "", false
		}
		encoded, ok := geminiProtoJSONTypeByNumber[n]
		if !ok {
			return "", false
		}
		return `"` + encoded + `"`, true
	default:
		return "", false
	}
}

func geminiProtoJSONInt64Replacement(val ojson.Result) (string, bool) {
	if val.Type != ojson.Number {
		return "", false
	}
	n, ok := parseSchemaNonNegativeInt(val.Raw)
	if !ok {
		return "", false
	}
	return strconv.Quote(strconv.FormatInt(n, 10)), true
}

func appendProtoJSONEdit(doc string, val ojson.Result, replacement string, edits *[]protoJSONEdit) {
	end := val.Index + len(val.Raw)
	if val.Index < 0 || end > len(doc) || doc[val.Index:end] != val.Raw {
		return
	}
	*edits = append(*edits, protoJSONEdit{offset: val.Index, end: end, replacement: replacement})
}

func applyProtoJSONEdits(doc string, edits []protoJSONEdit) string {
	if len(edits) == 0 {
		return doc
	}
	// Offsets are collected in walk order, which is not always document order.
	ordered := append([]protoJSONEdit(nil), edits...)
	for i := 1; i < len(ordered); i++ {
		j := i
		for j > 0 && ordered[j].offset < ordered[j-1].offset {
			ordered[j], ordered[j-1] = ordered[j-1], ordered[j]
			j--
		}
	}
	var sb strings.Builder
	sb.Grow(len(doc) + 16)
	cursor := 0
	for _, edit := range ordered {
		if edit.offset < cursor || edit.end > len(doc) {
			return doc
		}
		sb.WriteString(doc[cursor:edit.offset])
		sb.WriteString(edit.replacement)
		cursor = edit.end
	}
	sb.WriteString(doc[cursor:])
	return sb.String()
}
