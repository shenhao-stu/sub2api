package service

import (
	"encoding/json"
	"strings"

	"github.com/Wei-Shaw/sub2api/internal/pkg/apicompat"
	"github.com/tidwall/gjson"
)

// isClaudeAnthropicModel reports whether the resolved upstream model is a
// Claude model that supports Anthropic automatic prompt caching.
func isClaudeAnthropicModel(model string) bool {
	return strings.Contains(strings.ToLower(strings.TrimSpace(model)), "claude")
}

// applyChatCompletionsAnthropicAutoCache configures top-level automatic prompt
// caching on an Anthropic Messages request converted from OpenAI Chat
// Completions for Anthropic API-key upstreams serving Claude models.
//
// OAuth/SetupToken accounts follow the Claude Code mimicry breakpoint pipeline,
// and non-API-key upstreams (such as Vertex or Bedrock) or non-Claude models
// are left untouched. If the incoming Chat Completions payload explicitly sets
// top-level cache_control to null or false, automatic injection is skipped; if
// it supplies an ephemeral cache_control object, that object (including its
// trimmed ttl) is preserved.
func anthropicReqHasBlockCacheControl(req *apicompat.AnthropicRequest) bool {
	if req == nil {
		return false
	}
	for _, t := range req.Tools {
		if len(t.CacheControl) > 0 {
			return true
		}
	}
	if len(req.System) > 0 && strings.Contains(string(req.System), `"cache_control"`) {
		return true
	}
	for _, m := range req.Messages {
		if len(m.Content) > 0 && strings.Contains(string(m.Content), `"cache_control"`) {
			return true
		}
	}
	return false
}

func applyChatCompletionsAnthropicAutoCache(
	account *Account,
	mappedModel string,
	chatBody []byte,
	anthropicReq *apicompat.AnthropicRequest,
) {
	if account == nil || anthropicReq == nil {
		return
	}
	rawCC := gjson.GetBytes(chatBody, "cache_control")
	if account.Type != AccountTypeAPIKey || !isClaudeAnthropicModel(mappedModel) {
		if rawCC.Exists() {
			anthropicReq.CacheControl = nil
		}
		return
	}

	if rawCC.Exists() {
		if rawCC.Type == gjson.Null || rawCC.Type == gjson.False {
			anthropicReq.CacheControl = nil
			return
		}
		if rawCC.IsObject() {
			var cc apicompat.AnthropicCacheControl
			if err := json.Unmarshal([]byte(rawCC.Raw), &cc); err == nil {
				cc.Type = strings.TrimSpace(cc.Type)
				cc.TTL = strings.TrimSpace(cc.TTL)
				if cc.Type == "ephemeral" {
					if encoded, err := json.Marshal(cc); err == nil {
						anthropicReq.CacheControl = encoded
						return
					}
				}
			}
		}
	} else if len(anthropicReq.CacheControl) > 0 || anthropicReqHasBlockCacheControl(anthropicReq) {
		return
	}

	anthropicReq.CacheControl = json.RawMessage(`{"type":"ephemeral"}`)
}
