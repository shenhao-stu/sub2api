package service

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

// 另一个上游签发的工具调用编号可以很长（Gemini 兼容入口把思考签名编码在编号里）。
// 客户端带着这段历史换到 GPT 上游时，Responses 接口以 call_id 超过 64 字符拒绝整笔请求。
const overlongChatToolCallID = "call_3f9a1c0b7d2e4a5f6b8c__sig_340_" +
	"Q2lRQlBWMXhaZ0JzYjJOaGJDMTBhRzkxWjJoMExYTnBaMjVoZEhWeVpTMW1iM0l0ZEdWemRITXRiMjVzZVMxdWIzUXRZUzF5WldGc0xYTnBaMjVoZEhWeVpRbz0" +
	"Q2lRQlBWMXhaZ0JzYjJOaGJDMTBhRzkxWjJoMExYTnBaMjVoZEhWeVpTMW1iM0l0ZEdWemRITXRiMjVzZVMxdWIzUXRZUzF5WldGc0xYTnBaMjVoZEhWeVpRbz0"

func forwardChatWithToolHistory(t *testing.T, model string, callIDs ...string) []byte {
	t.Helper()
	messages := []map[string]any{{"role": "user", "content": "run them"}}
	var calls []map[string]any
	for _, id := range callIDs {
		calls = append(calls, map[string]any{"id": id, "type": "function", "function": map[string]any{"name": "exec", "arguments": `{"cmd":"pwd"}`}})
	}
	messages = append(messages, map[string]any{"role": "assistant", "content": nil, "tool_calls": calls})
	for _, id := range callIDs {
		messages = append(messages, map[string]any{"role": "tool", "tool_call_id": id, "content": "/home"})
	}
	body, err := json.Marshal(map[string]any{"model": model, "messages": messages, "stream": false})
	require.NoError(t, err)

	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", bytes.NewReader(body))
	stream := strings.Join([]string{
		`data: {"type":"response.completed","response":{"id":"resp_1","object":"response","model":"` + model + `","status":"completed","output":[{"type":"message","id":"msg_1","role":"assistant","status":"completed","content":[{"type":"output_text","text":"ok"}]}],"usage":{"input_tokens":11,"output_tokens":5,"total_tokens":16}}}`,
		"", "data: [DONE]", "", "",
	}, "\n")
	upstream := &httpUpstreamRecorder{responses: []*http.Response{
		{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": []string{"text/event-stream"}}, Body: io.NopCloser(strings.NewReader(stream))},
	}}
	svc := &OpenAIGatewayService{cfg: structuredInputRetryTestConfig(), httpUpstream: upstream}
	_, err = svc.ForwardAsChatCompletions(context.Background(), c, structuredInputRetryTestAccount(), body, "", model)
	require.NoError(t, err)
	require.Len(t, upstream.bodies, 1)
	require.Equal(t, "/v1/responses", upstream.requests[0].URL.Path)
	return upstream.bodies[0]
}

func responsesInputCallIDs(t *testing.T, outbound []byte, itemType string) []string {
	t.Helper()
	var ids []string
	gjson.GetBytes(outbound, "input").ForEach(func(_, item gjson.Result) bool {
		if item.Get("type").String() == itemType {
			ids = append(ids, item.Get("call_id").String())
		}
		return true
	})
	return ids
}

func TestForwardAsChatCompletions_GPTUpstreamGetsCallIDsWithinResponsesLimit(t *testing.T) {
	require.Greater(t, len(overlongChatToolCallID), 64)
	otherLong := overlongChatToolCallID + "_b"
	const short = "call_abc123"

	outbound := forwardChatWithToolHistory(t, "gpt-6.2-sol", overlongChatToolCallID, short, otherLong)
	calls := responsesInputCallIDs(t, outbound, "function_call")
	outputs := responsesInputCallIDs(t, outbound, "function_call_output")
	require.Len(t, calls, 3)
	require.Equal(t, calls, outputs, "每个结果仍指向自己的调用")
	for _, id := range calls {
		require.LessOrEqual(t, len(id), 64)
		require.NotEmpty(t, id)
	}
	require.Equal(t, short, calls[1], "不超限的编号原样发出")
	require.NotEqual(t, calls[0], calls[2], "不同的长编号不能撞在一起")
	require.NotContains(t, string(outbound), overlongChatToolCallID)

	again := forwardChatWithToolHistory(t, "gpt-6.2-sol", overlongChatToolCallID, short, otherLong)
	require.Equal(t, calls, responsesInputCallIDs(t, again, "function_call"), "同一段历史每轮得到同样的编号，前缀缓存才稳定")
}

func TestForwardAsChatCompletions_ShortCallIDsLeaveTheRequestUntouched(t *testing.T) {
	outbound := forwardChatWithToolHistory(t, "gpt-6.2-sol", "call_abc123", "call_def456")
	require.Equal(t, []string{"call_abc123", "call_def456"}, responsesInputCallIDs(t, outbound, "function_call"))
	require.Equal(t, []string{"call_abc123", "call_def456"}, responsesInputCallIDs(t, outbound, "function_call_output"))
}

func TestForwardAsChatCompletions_GeminiUpstreamKeepsSignedCallIDs(t *testing.T) {
	outbound := forwardChatWithToolHistory(t, "gemini-2.5-pro", overlongChatToolCallID)
	require.Equal(t, []string{overlongChatToolCallID}, responsesInputCallIDs(t, outbound, "function_call"), "编号里的思考签名要原样回到 Gemini 上游")
	require.Equal(t, []string{overlongChatToolCallID}, responsesInputCallIDs(t, outbound, "function_call_output"))
}

func TestLimitResponsesInputCallIDs(t *testing.T) {
	short := json.RawMessage(`[{"type":"message","role":"user","content":"hi"},{"type":"function_call","call_id":"call_1","name":"f","arguments":"{}"}]`)
	require.Equal(t, string(short), string(limitResponsesInputCallIDs(short)), "没有超限编号时字节不变")

	require.Equal(t, `"plain text input"`, string(limitResponsesInputCallIDs(json.RawMessage(`"plain text input"`))))
	require.Nil(t, limitResponsesInputCallIDs(nil))

	long := strings.Repeat("x", 65)
	exact := strings.Repeat("y", 64)
	in := json.RawMessage(`[{"type":"function_call","call_id":"` + long + `","name":"f","arguments":"{\"a\":1}"},{"type":"function_call","call_id":"` + exact + `","name":"g","arguments":"{}"},{"type":"function_call_output","call_id":"` + long + `","output":"done"},{"type":"function_call_output","call_id":"` + exact + `","output":"ok"}]`)
	out := limitResponsesInputCallIDs(in)
	items := gjson.ParseBytes(out).Array()
	require.Len(t, items, 4)
	limited := items[0].Get("call_id").String()
	require.Len(t, limited, 64)
	require.True(t, strings.HasPrefix(limited, "call_"))
	require.Equal(t, limited, items[2].Get("call_id").String())
	require.Equal(t, exact, items[1].Get("call_id").String(), "正好 64 字符不动")
	require.Equal(t, exact, items[3].Get("call_id").String())
	require.Equal(t, `{"a":1}`, items[0].Get("arguments").String())
	require.Equal(t, "done", items[2].Get("output").String())
}
