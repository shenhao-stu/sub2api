package service

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"

	"github.com/gin-gonic/gin"
	"github.com/tidwall/gjson"
)

// OpenAIWSAstraPersistentScopeExtraKey opts one upstream into short native
// Astra continuations for an exact authenticated "group-id:api-key-id" pair.
// The existing positive WS threshold remains mandatory. No opaque state is
// made transferable by this flag.
const OpenAIWSAstraPersistentScopeExtraKey = "openai_ws_astra_persistent_scope"

type astraPersistentWSKey struct{}

func astraPersistentWS(req *http.Request) bool {
	enabled, _ := req.Context().Value(astraPersistentWSKey{}).(bool)
	return enabled
}

// Include the first turn, even when no tool or reasoning has been returned
// yet. Starting WS only after the first omitted item loses the parent. Keep
// the original client history intact; the existing socket proof decides if
// the previous response may be used. A cold connection inherits no state.
func scopeOpenAIResponsesTransport(req *http.Request, c *gin.Context, account *Account, body []byte) *http.Request {
	req = scopeOpenAIWSUpgrade(req, c)
	if account == nil || c == nil || c.Request == nil || account.getExtraInt(OpenAIWSUpgradeMinBytesExtraKey) <= 0 {
		return req
	}
	policy := account.GetExtraString(OpenAIWSAstraPersistentScopeExtraKey)
	if policy == "" {
		return req
	}
	key := getAPIKeyFromContext(c)
	if key == nil || key.ID <= 0 || key.UserID <= 0 || key.GroupID == nil || *key.GroupID <= 0 ||
		policy != fmt.Sprintf("%d:%d", *key.GroupID, key.ID) {
		return req
	}
	scope, _ := req.Context().Value(openAIWSUpgradeScopeKey{}).(string)
	if scope == "" || !isOpenAIResponsesLiteHeader(req.Header.Get(responsesLiteHeader)) {
		return req
	}
	// A gateway user header can only partition authenticated scope further.
	// Never use it as authorization or emit it to the provider.
	ids := c.Request.Header.Values(AccountAffinityHeader)
	if len(ids) != 1 || ids[0] == "" || ids[0][0] == '0' || ids[0] != strings.TrimSpace(ids[0]) {
		return req
	}
	if _, ok := AffinityTagFromUserID("", ids[0]); !ok {
		return req
	}
	if !isNativePersistentAstra(body) {
		return req
	}
	thread := c.Request.Header.Values("Thread-Id")
	if len(thread) > 1 || len(c.Request.Header.Values("Session-Id")) > 1 {
		return req
	}
	// Some clients supply a thread solely in client_metadata. Its value
	// can only subdivide an existing authenticated scope. Do not include
	// per-turn IDs or window IDs, which would defeat legitimate increments.
	metaThread := parseRawJSONView(body).Get("client_metadata.thread_id")
	partition, _ := json.Marshal([]string{scope, policy, c.GetHeader("Thread-Id"), metaThread.Str})
	digest := sha256.Sum256(partition)
	ctx := context.WithValue(req.Context(), openAIWSUpgradeScopeKey{}, fmt.Sprintf("%x", digest[:]))
	return req.WithContext(context.WithValue(ctx, astraPersistentWSKey{}, true))
}

func isNativePersistentAstra(body []byte) bool {
	root := parseRawJSONView(body)
	if root.Get("model").Str != "gpt-6.3-astra" || root.Get("stream").Type != gjson.True ||
		root.Get("store").Type != gjson.False || !root.Get("input").IsArray() ||
		root.Get("previous_response_id").Exists() || root.Get("conversation").Exists() ||
		root.Get("reasoning.context").Str != "all_turns" {
		return false
	}
	k := root.Get("prompt_cache_key")
	if k.Type != gjson.String || strings.TrimSpace(k.Str) == "" || len(k.Str) > 512 {
		return false
	}
	if i, e := latestResponsesInputEffort(body, nil); i >= 0 {
		return e == "disabled" || e == "persistent"
	}
	e := root.Get("reasoning.effort").Str
	return e == "disabled" || e == "persistent" || root.Get("reasoning.experimental.persistent").IsObject()
}
