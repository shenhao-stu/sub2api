package service

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestNativeClaudeStandaloneWebSearch(t *testing.T) {
	for _, example := range []struct {
		name, tools, want string
	}{
		{"CLI search", `[{"type":"web_search_20250305","name":"web_search","max_uses":8}]`, ""},
		{"basic search", `[{"name":"web_search","type":"web_search_20250305"}]`, ""},
		{"domain constraint", `[{"name":"web_search","type":"web_search_20250305","allowed_domains":["example.org"]}]`, ""},
		{"custom", `[{"name":"Read","input_schema":{"type":"object"}}]`, ""},
		{"custom same name", `[{"name":"web_search","input_schema":{}}]`, ""},
		{"missing custom schema", `[{"name":"Read"}]`, "tools[0].input_schema"},
		{"missing type", `[{"name":"web_search"}]`, "tools[0].input_schema"},
		{"wrong name", `[{"name":"Read","type":"web_search_20250305"}]`, "tools[0].input_schema"},
		{"unknown version", `[{"name":"web_search","type":"web_search_99999999"}]`, "tools[0].input_schema"},
		{"explicit null", `[{"name":"web_search","type":"web_search_20250305","input_schema":null}]`, "tools[0].input_schema"},
		{"wrong type", `[{"name":"web_search","type":"web_search_20250305","input_schema":[]}]`, "tools[0].input_schema"},
		{"unsupported mixed invocation", `[{"name":"web_search","type":"web_search_20250305"},{"name":"Read","input_schema":{}}]`, "tools[0].input_schema"},
		{"invalid description", `[{"name":"web_search","type":"web_search_20250305","description":true}]`, "tools[0].description"},
		{"duplicate custom names", `[{"name":"Read","input_schema":{}},{"name":"Read","input_schema":{}}]`, "tools[1].name"},
	} {
		t.Run(example.name, func(t *testing.T) {
			raw := `{"model":"claude-sonnet-5-6","tools":` + example.tools + `}`
			b := []byte(raw)
			err := ValidateNativeClaudeToolDefinitions(b)
			if example.want != "" {
				require.ErrorContains(t, err, example.want)
			} else {
				require.NoError(t, err)
			}
			require.Equal(t, raw, string(b))
		})
	}
}
