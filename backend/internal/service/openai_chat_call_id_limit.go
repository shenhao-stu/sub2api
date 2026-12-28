package service

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"strings"

	"github.com/tidwall/gjson"
)

// responsesCallIDMaxLength 是 OpenAI Responses 接口对 call_id 的长度上限。
const responsesCallIDMaxLength = 64

// openAIResponsesEnforcesCallIDLimit 报告上游模型是否按 64 字符上限校验 call_id。
// 只认 GPT 系列：Gemini 兼容上游把思考签名编码在工具调用编号里，编号必须原样回传。
func openAIResponsesEnforcesCallIDLimit(upstreamModel string) bool {
	return strings.HasPrefix(strings.ToLower(strings.TrimSpace(upstreamModel)), "gpt-")
}

// limitResponsesInputCallIDs 把 Responses input 里超过上限的 call_id 换成由原值决定的短编号。
// 调用与它的结果得到同一个编号，同一段历史每轮得到同样的结果；没有超限编号时原样返回 input。
//
// The input is read once and rebuilt once. Every over-long value is located by
// its offset while iterating, then the output is assembled from the untouched
// stretches between them, so the cost is linear in the input no matter how many
// ids are replaced. Rewriting the input per id made it quadratic.
func limitResponsesInputCallIDs(input json.RawMessage) json.RawMessage {
	if len(input) == 0 {
		return input
	}
	parsed := gjson.ParseBytes(input)
	if !parsed.IsArray() {
		return input
	}
	// start and end delimit the raw JSON string, quotes included, within input.
	type replacement struct {
		start, end int
		id         string
	}
	var replacements []replacement
	last := 0
	parsed.ForEach(func(_, item gjson.Result) bool {
		id := item.Get("call_id")
		if id.Type != gjson.String || len(id.String()) <= responsesCallIDMaxLength {
			return true
		}
		start, end := id.Index, id.Index+len(id.Raw)
		// Offsets only ever move forward through a well-formed array. Anything
		// else means they cannot be trusted, and the input is left as it is.
		if start < last || end > len(input) || string(input[start:end]) != id.Raw {
			replacements = nil
			return false
		}
		replacements = append(replacements, replacement{start: start, end: end, id: limitedResponsesCallID(id.String())})
		last = end
		return true
	})
	if len(replacements) == 0 {
		return input
	}
	out := make([]byte, 0, len(input))
	last = 0
	for _, r := range replacements {
		out = append(out, input[last:r.start]...)
		out = append(out, '"')
		out = append(out, r.id...)
		out = append(out, '"')
		last = r.end
	}
	return append(out, input[last:]...)
}

func limitedResponsesCallID(id string) string {
	const prefix = "call_"
	digest := sha256.Sum256([]byte("sub2api:responses-call-id:v1:" + id))
	return prefix + hex.EncodeToString(digest[:])[:responsesCallIDMaxLength-len(prefix)]
}
