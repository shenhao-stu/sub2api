package service

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math/rand"
	"net/http"
	"net/http/httptest"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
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

// sequentialLimitResponsesInputCallIDs is the original implementation, kept as
// the reference: it rewrote the whole input once per over-long call_id.
func sequentialLimitResponsesInputCallIDs(input json.RawMessage) json.RawMessage {
	if len(input) == 0 {
		return input
	}
	parsed := gjson.ParseBytes(input)
	if !parsed.IsArray() {
		return input
	}
	type replacement struct {
		index int
		id    string
	}
	var replacements []replacement
	index := 0
	parsed.ForEach(func(_, item gjson.Result) bool {
		if id := item.Get("call_id"); id.Type == gjson.String && len(id.String()) > responsesCallIDMaxLength {
			replacements = append(replacements, replacement{index: index, id: limitedResponsesCallID(id.String())})
		}
		index++
		return true
	})
	if len(replacements) == 0 {
		return input
	}
	out := []byte(input)
	for _, r := range replacements {
		updated, err := sjson.SetBytes(out, strconv.Itoa(r.index)+".call_id", r.id)
		if err != nil {
			return input
		}
		out = updated
	}
	return out
}

// randomResponsesInput builds a JSON array whose items exercise every shape the
// rewrite has to step over or leave alone.
func randomResponsesInput(rng *rand.Rand) json.RawMessage {
	space := func() string {
		return []string{"", "", "", " ", "\n", "\t ", "  \r\n"}[rng.Intn(7)]
	}
	callID := func() string {
		length := []int{0, 1, 63, 64, 65, 66, 120, 300}[rng.Intn(8)]
		alphabet := []string{"a", "Z", "9", "_", "-", "/", "é", "调", `\"`, `\\`, `\u00e9`, `\n`, `\/`}
		var b strings.Builder
		for n := 0; n < length; n++ {
			b.WriteString(alphabet[rng.Intn(len(alphabet))])
		}
		return `"` + b.String() + `"`
	}
	value := func() string {
		switch rng.Intn(10) {
		case 0:
			return "12345678901234567890123456789012345678901234567890123456789012345678901234567890"
		case 1:
			return "null"
		case 2:
			return `{"call_id":` + callID() + `}`
		case 3:
			return `[` + callID() + `]`
		default:
			return callID()
		}
	}
	key := func() string {
		return []string{`"call_id"`, `"call_id"`, `"call_id"`, `"call\u005fid"`, `"Call_id"`, `"call_id "`, `"id"`}[rng.Intn(7)]
	}
	member := func() string {
		return key() + space() + ":" + space() + value()
	}
	item := func() string {
		switch rng.Intn(12) {
		case 0:
			return `"call_id"`
		case 1:
			return "42"
		case 2:
			return `[{"call_id":` + callID() + `}]`
		case 3:
			return "{}"
		case 4:
			return `{"nested":{"call_id":` + callID() + `},` + member() + `}`
		case 5:
			return "{" + space() + member() + space() + "," + space() + member() + space() + "}"
		default:
			return `{"type":"function_call",` + space() + member() + `,"arguments":"{\"call_id\":\"x\"}"` + space() + `}`
		}
	}
	var b strings.Builder
	b.WriteString(space() + "[" + space())
	for n, count := 0, rng.Intn(9); n < count; n++ {
		if n > 0 {
			b.WriteString(space() + "," + space())
		}
		b.WriteString(item())
	}
	b.WriteString(space() + "]" + space())
	return json.RawMessage(b.String())
}

func TestLimitResponsesInputCallIDs_MatchesSequentialRewrite(t *testing.T) {
	fixed := []string{
		``, `null`, `"text"`, `{}`, `[]`, ` [ ] `, `{"call_id":"` + strings.Repeat("x", 80) + `"}`,
		`[{"call_id":"` + strings.Repeat("x", 80) + `"}]`,
		`[{"call_id":"` + strings.Repeat("x", 80) + `","call_id":"` + strings.Repeat("y", 80) + `"}]`,
		`[{"call\u005fid":"` + strings.Repeat("x", 80) + `"},{"call_id":"` + strings.Repeat(`\u00e9`, 33) + `"}]`,
		`[{"call_id":"` + strings.Repeat(`\u00e9`, 32) + `"},{"call_id":` + strings.Repeat("9", 80) + `}]`,
		"\n[\n  {\n    \"call_id\" : \"" + strings.Repeat("x", 65) + "\"\n  }\n]\n",
	}
	for _, in := range fixed {
		require.Equal(t, string(sequentialLimitResponsesInputCallIDs(json.RawMessage(in))), string(limitResponsesInputCallIDs(json.RawMessage(in))), in)
	}

	rng := rand.New(rand.NewSource(20261229))
	rewritten := 0
	for n := 0; n < 3000; n++ {
		in := randomResponsesInput(rng)
		require.True(t, json.Valid(in), string(in))
		want := sequentialLimitResponsesInputCallIDs(in)
		got := limitResponsesInputCallIDs(in)
		require.Equal(t, string(want), string(got), string(in))
		if string(want) != string(in) {
			rewritten++
			require.True(t, json.Valid(got), string(got))
		}
	}
	require.Greater(t, rewritten, 500, "the generator must actually produce over-long call ids")
}

// Each over-long call_id used to cost a rewrite of the whole input, so a history
// with thousands of them took time and memory quadratic in its size.
func TestLimitResponsesInputCallIDs_ManyOverlongIDsCostLinearWork(t *testing.T) {
	const pairs = 5000
	var b strings.Builder
	b.WriteString("[")
	ids := make([]string, pairs)
	for n := 0; n < pairs; n++ {
		ids[n] = fmt.Sprintf("call_%05d__sig_%s", n, strings.Repeat("Q2lRQlBWMXhaZ0Jz", 68))
		if n > 0 {
			b.WriteString(",")
		}
		b.WriteString(`{"type":"function_call","call_id":"` + ids[n] + `","name":"exec","arguments":"{}"},`)
		b.WriteString(`{"type":"function_call_output","call_id":"` + ids[n] + `","output":"/home"}`)
	}
	b.WriteString("]")
	in := json.RawMessage(b.String())
	require.Greater(t, len(in), 11<<20, "about the size of the reported request")

	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	started := time.Now()
	out := limitResponsesInputCallIDs(in)
	elapsed := time.Since(started)
	runtime.ReadMemStats(&after)
	t.Logf("%d over-long call ids in %d bytes: %s, %d bytes allocated", 2*pairs, len(in), elapsed, after.TotalAlloc-before.TotalAlloc)

	// One rewrite per id allocates ids x input bytes, here over 100 GiB. A single
	// pass stays within a few copies of the input however slow the machine is.
	require.Less(t, after.TotalAlloc-before.TotalAlloc, uint64(8*len(in)))
	require.Less(t, elapsed, 2*time.Second, "took several seconds when every id rewrote the input")

	require.True(t, json.Valid(out))
	items := gjson.ParseBytes(out).Array()
	require.Len(t, items, 2*pairs)
	seen := make(map[string]struct{}, pairs)
	for n := 0; n < pairs; n++ {
		call, output := items[2*n].Get("call_id").String(), items[2*n+1].Get("call_id").String()
		require.Equal(t, limitedResponsesCallID(ids[n]), call)
		require.Equal(t, call, output, "a result still points to its call")
		require.LessOrEqual(t, len(call), responsesCallIDMaxLength)
		seen[call] = struct{}{}
	}
	require.Len(t, seen, pairs, "distinct ids stay distinct")
	require.Equal(t, "exec", items[0].Get("name").String())
	require.Equal(t, "/home", items[2*pairs-1].Get("output").String())
}
