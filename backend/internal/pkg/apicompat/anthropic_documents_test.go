package apicompat

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"
)

func documentRequest(t *testing.T, model string) []ResponsesInputItem {
	t.Helper()
	var req AnthropicRequest
	require.NoError(t, json.Unmarshal([]byte(`{"model":"`+model+`","max_tokens":100,"messages":[
		{"role":"user","content":[
			{"type":"text","text":"read"},
			{"type":"document","title":"a","source":{"type":"base64","media_type":"application/pdf","data":"JVBERi0="}},
			{"type":"document","source":{"type":"text","media_type":"text/plain","data":"plain"}},
			{"type":"document","source":{"type":"content","content":[{"type":"text","text":"block"},{"type":"image","source":{"type":"base64","media_type":"image/png","data":"iVBO"}}]}},
			{"type":"document","source":{"type":"content","content":"whole"}},
			{"type":"document","source":{"type":"url","url":"https://example.com/a.pdf"}},
			{"type":"document"}]},
		{"role":"assistant","content":[{"type":"tool_use","id":"toolu_1","name":"Read","input":{}}]},
		{"role":"user","content":[{"type":"tool_result","tool_use_id":"toolu_1","content":[
			{"type":"text","text":"PDF read"},
			{"type":"document","source":{"type":"base64","media_type":"application/vnd.ms-excel","data":"0M8R"}}]}]}]}`), &req))
	out, err := AnthropicToResponses(&req)
	require.NoError(t, err)
	var items []ResponsesInputItem
	require.NoError(t, json.Unmarshal(out.Input, &items))
	return items
}

func contentParts(t *testing.T, item ResponsesInputItem) []ResponsesContentPart {
	t.Helper()
	var parts []ResponsesContentPart
	require.NoError(t, json.Unmarshal(item.Content, &parts))
	return parts
}

func TestAnthropicDocumentsReachGemini(t *testing.T) {
	items := documentRequest(t, "gemini-4-neon")
	require.Len(t, items, 4)
	require.Equal(t, []ResponsesContentPart{
		{Type: "input_text", Text: "read"},
		{Type: "input_file", FileData: "data:application/pdf;base64,JVBERi0="},
		{Type: "input_text", Text: "plain"},
		{Type: "input_text", Text: "block"},
		{Type: "input_image", ImageURL: "data:image/png;base64,iVBO"},
		{Type: "input_text", Text: "whole"},
		{Type: "input_text", Text: "[Attached document: https://example.com/a.pdf]"},
	}, contentParts(t, items[0]))
	require.Equal(t, "PDF read", items[2].Output)
	require.Equal(t, []ResponsesContentPart{
		{Type: "input_file", FileData: "data:application/vnd.ms-excel;base64,0M8R"},
	}, contentParts(t, items[3]))
}

func TestAnthropicDocumentsForOtherModelsStayAsTheyWere(t *testing.T) {
	items := documentRequest(t, "gpt-5.5")
	require.Len(t, items, 3)
	require.Equal(t, []ResponsesContentPart{{Type: "input_text", Text: "read"}}, contentParts(t, items[0]))
}
