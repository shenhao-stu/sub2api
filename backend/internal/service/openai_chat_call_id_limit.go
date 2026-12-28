package service

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"strconv"
	"strings"

	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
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
func limitResponsesInputCallIDs(input json.RawMessage) json.RawMessage {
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

func limitedResponsesCallID(id string) string {
	const prefix = "call_"
	digest := sha256.Sum256([]byte("sub2api:responses-call-id:v1:" + id))
	return prefix + hex.EncodeToString(digest[:])[:responsesCallIDMaxLength-len(prefix)]
}
