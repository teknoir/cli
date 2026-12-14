package council

import (
	"encoding/json"
	"testing"

	"github.com/anthropics/anthropic-sdk-go"
)

// strictUnsupported are JSON Schema keywords the Messages API refuses in a strict tool's schema
// ("For 'array' type, property 'maxItems' is not supported"): one of them fails every model call.
var strictUnsupported = map[string]bool{
	"minLength": true, "maxLength": true, "pattern": true, "format": true,
	"minimum": true, "maximum": true, "exclusiveMinimum": true, "exclusiveMaximum": true, "multipleOf": true,
	"minItems": true, "maxItems": true, "uniqueItems": true, "minProperties": true, "maxProperties": true,
}

func TestStrictToolSchemasUseSupportedKeywords(t *testing.T) {
	tools := []anthropic.ToolUnionParam{
		runTnctlTool(), runHostTool(), runDesktopTool(), readResultTool(),
		conveneTool([]string{"coder"}), readSkillTool([]string{"guide"}),
		desktopWindowsTool(), desktopPeekTool(), desktopWindowTool(),
		desktopOpenTool(), desktopClipboardTool(),
	}
	for _, tool := range tools {
		p := tool.OfTool
		if p == nil || !p.Strict.Valid() || !p.Strict.Value {
			continue
		}
		raw, err := json.Marshal(p.InputSchema)
		if err != nil {
			t.Fatalf("%s: %v", p.Name, err)
		}
		var schema any
		if err := json.Unmarshal(raw, &schema); err != nil {
			t.Fatalf("%s: %v", p.Name, err)
		}
		walkSchema(t, p.Name, "", schema)
	}
}

func walkSchema(t *testing.T, tool, path string, v any) {
	t.Helper()
	switch n := v.(type) {
	case map[string]any:
		for k, child := range n {
			if strictUnsupported[k] && !isPropertiesMap(path) {
				t.Errorf("%s: strict schema has %q at %s", tool, k, path)
			}
			walkSchema(t, tool, path+"/"+k, child)
		}
	case []any:
		for _, child := range n {
			walkSchema(t, tool, path, child)
		}
	}
}

// isPropertiesMap reports whether path names a properties object, whose keys are property names
// (a property may be called "format"), not keywords.
func isPropertiesMap(path string) bool {
	return len(path) >= len("/properties") && path[len(path)-len("/properties"):] == "/properties"
}
