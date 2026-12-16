//go:build unit

package service

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/pkg/apicompat"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

// A Gemini relay answers on Responses and lists the searches a turn ran as
// completed web_search_call items, after the text they grounded. Its caller
// prices them, so the usage of a Chat or Messages answer carries the count.
// That is all of it: this ledger does not meter, charge or receipt them, and a
// turn that failed is handled as it was.

const relaySearchMessage = `{"type":"message","id":"msg_1","role":"assistant","status":"completed","content":[{"type":"output_text","text":"grounded answer","annotations":[]}]}`

func relaySearchItem(n string) string {
	return `{"type":"web_search_call","id":"ws_seed_` + n + `","status":"completed","action":{"type":"search","query":"query ` + n + `"}}`
}

func relaySearchEvent(data string) string { return "data: " + data + "\n\n" }

// relaySearchAnswered is a turn that answered and then listed two searches.
func relaySearchAnswered(model string) string {
	final := `{"id":"resp_search","object":"response","model":"` + model + `","status":"completed","output":[` + relaySearchMessage + `,` + relaySearchItem("0") + `,` + relaySearchItem("1") + `],"usage":{"input_tokens":100,"output_tokens":20,"total_tokens":120}}`
	return relaySearchEvent(`{"type":"response.created","response":{"id":"resp_search","model":"`+model+`"}}`) +
		relaySearchEvent(`{"type":"response.output_item.added","output_index":0,"item":{"type":"message","id":"msg_1","role":"assistant","status":"in_progress","content":[]}}`) +
		relaySearchEvent(`{"type":"response.output_text.delta","item_id":"msg_1","output_index":0,"content_index":0,"delta":"grounded answer"}`) +
		relaySearchEvent(`{"type":"response.output_item.done","output_index":0,"item":`+relaySearchMessage+`}`) +
		relaySearchEvent(`{"type":"response.output_item.added","output_index":1,"item":`+strings.Replace(relaySearchItem("0"), "completed", "in_progress", 1)+`}`) +
		relaySearchEvent(`{"type":"response.output_item.done","output_index":1,"item":`+relaySearchItem("0")+`}`) +
		relaySearchEvent(`{"type":"response.output_item.added","output_index":2,"item":`+strings.Replace(relaySearchItem("1"), "completed", "in_progress", 1)+`}`) +
		relaySearchEvent(`{"type":"response.output_item.done","output_index":2,"item":`+relaySearchItem("1")+`}`) +
		relaySearchEvent(`{"type":"response.completed","response":`+final+`}`)
}

// relaySearchFailed is a turn that searched once and then failed.
func relaySearchFailed(model, usage string) string {
	final := `{"id":"resp_search","object":"response","model":"` + model + `","status":"failed","error":{"type":"server_error","message":"The server is overloaded"},"output":[` + relaySearchItem("0") + `]` + usage + `}`
	return relaySearchEvent(`{"type":"response.created","response":{"id":"resp_search","model":"`+model+`"}}`) +
		relaySearchEvent(`{"type":"response.output_item.done","output_index":0,"item":`+relaySearchItem("0")+`}`) +
		relaySearchEvent(`{"type":"response.failed","response":`+final+`}`)
}

func runRelaySearchTurn(svc *OpenAIGatewayService, account *Account, c *gin.Context, chat, sse bool, model, upstream, body string) (*OpenAIForwardResult, error) {
	resp := &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": []string{"text/event-stream"}}, Body: io.NopCloser(strings.NewReader(body))}
	switch {
	case chat && sse:
		return svc.handleChatStreamingResponse(resp, c, account, model, model, upstream, time.Now(), 0)
	case chat:
		return svc.handleChatBufferedStreamingResponse(resp, c, account, model, model, upstream, time.Now())
	case sse:
		return svc.handleAnthropicStreamingResponse(resp, c, account, model, model, upstream, time.Now())
	default:
		return svc.handleAnthropicBufferedStreamingResponse(resp, c, account, model, model, upstream, time.Now())
	}
}

func relaySearchContext(chat bool) (*gin.Context, *httptest.ResponseRecorder) {
	gin.SetMode(gin.TestMode)
	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequest(http.MethodPost, map[bool]string{true: "/v1/chat/completions", false: "/v1/messages"}[chat], nil)
	return c, rec
}

func relaySearchName(name string, chat, sse bool) string {
	return name + map[bool]string{true: "-chat", false: "-messages"}[chat] + map[bool]string{true: "-sse", false: "-json"}[sse]
}

// eachRelaySearchPayload reads what the caller received, frame by frame.
func eachRelaySearchPayload(rec *httptest.ResponseRecorder, sse bool, read func([]byte)) {
	if sse {
		forEachOpenAISSEDataPayload(rec.Body.String(), read)
		return
	}
	read(rec.Body.Bytes())
}

func TestGeminiRelaySearchCountReachesTheCaller(t *testing.T) {
	for _, tc := range []struct {
		name, model, upstream string
		told                  int64
	}{
		{"gemini", "gemini-3.8-flash", "gemini-3.8-flash-medium", 2},
		// The same items from another provider's model are passed as before.
		{"other_model", "gpt-6-sol", "gpt-6-sol", 0},
	} {
		for _, chat := range []bool{true, false} {
			for _, sse := range []bool{true, false} {
				t.Run(relaySearchName(tc.name, chat, sse), func(t *testing.T) {
					c, rec := relaySearchContext(chat)
					svc := &OpenAIGatewayService{cfg: rawChatCompletionsTestConfig()}
					result, err := runRelaySearchTurn(svc, rawChatCompletionsTestAccount(), c, chat, sse, tc.model, tc.upstream, relaySearchAnswered(tc.upstream))
					require.NoError(t, err)
					require.Equal(t, 0, result.SearchCount, "the search surcharge of this ledger is Grok's")
					require.Nil(t, result.Usage.ServerToolUse, "the usage this ledger records")
					require.Equal(t, 100, result.Usage.InputTokens)
					require.Equal(t, 20, result.Usage.OutputTokens)

					told, toolUses, text := int64(0), 0, ""
					eachRelaySearchPayload(rec, sse, func(data []byte) {
						for _, path := range []string{"usage.server_tool_use.web_search_requests", "message.usage.server_tool_use.web_search_requests"} {
							if n := gjson.GetBytes(data, path).Int(); n > told {
								told = n
							}
						}
						if gjson.GetBytes(data, "content_block.type").String() == "server_tool_use" {
							toolUses++
						}
						for _, block := range gjson.GetBytes(data, "content").Array() {
							if block.Get("type").String() == "server_tool_use" {
								toolUses++
							}
							text += block.Get("text").String()
						}
						text += gjson.GetBytes(data, "choices.0.delta.content").String() + gjson.GetBytes(data, "choices.0.message.content").String() + gjson.GetBytes(data, "delta.text").String()
					})
					require.Equal(t, tc.told, told, "search count told to the caller")
					require.Equal(t, "grounded answer", text)
					if !chat {
						// Messages lists a search as a block whoever the provider is.
						require.Equal(t, 2, toolUses)
					}
				})
			}
		}
	}
}

// The receipt of a Chat turn states what this ledger holds. A count passed to
// the caller is not in it, and must not keep the receipt from being written.
func TestGeminiRelaySearchCountLeavesTheChatReceiptAlone(t *testing.T) {
	model, upstream := "gemini-3.8-flash", "gemini-3.8-flash-medium"
	for _, sse := range []bool{true, false} {
		t.Run(relaySearchName("gemini", true, sse), func(t *testing.T) {
			repo := &chatReceiptCaptureRepo{}
			svc := &OpenAIGatewayService{cfg: rawChatCompletionsTestConfig(), usageLogRepo: repo}
			account := rawChatCompletionsTestAccount()
			capture := &chatReceiptCapture{claim: &ChatUsageReceiptClaim{APIKeyID: 99, RequestID: "2c4e888b-836b-4992-9ff1-dc1699488902", Model: model, Endpoint: ChatReceiptEndpoint}}
			ctx := context.WithValue(context.Background(), chatReceiptContextKey{}, capture)
			c, rec := relaySearchContext(true)
			c.Request = c.Request.WithContext(ctx)

			result, err := runRelaySearchTurn(svc, account, c, true, sse, model, upstream, relaySearchAnswered(upstream))
			require.NoError(t, err)
			svc.completeChatUsageReceipt(ctx, c, account, result, err)

			told := int64(0)
			eachRelaySearchPayload(rec, sse, func(data []byte) {
				if n := gjson.GetBytes(data, "usage.server_tool_use.web_search_requests").Int(); n > told {
					told = n
				}
			})
			require.Equal(t, int64(2), told, "search count told to the caller")
			require.NotNil(t, capture.meter)
			require.Equal(t, 0, capture.meter.WebSearchCalls)
			require.NotNil(t, repo.receipt, "the receipt is written, not left pending")
			require.Equal(t, "wire_final", repo.receipt.Source)
			require.Equal(t, 0, repo.receipt.WebSearchCalls)
			require.Equal(t, 100, repo.receipt.InputTokens)
			require.Equal(t, 20, repo.receipt.OutputTokens)
		})
	}
}

// A turn that failed tells the caller no count, with or without token usage,
// and a buffered one that reported no tokens still goes to the next account.
func TestGeminiRelayTurnThatFailedAfterASearchTellsNoCount(t *testing.T) {
	model, upstream := "gemini-3.8-flash", "gemini-3.8-flash-medium"
	for _, usage := range []struct{ name, json string }{
		{"tokens", `,"usage":{"input_tokens":100,"output_tokens":20,"total_tokens":120}`},
		{"no_tokens", ``},
	} {
		for _, chat := range []bool{true, false} {
			for _, sse := range []bool{true, false} {
				t.Run(relaySearchName(usage.name, chat, sse), func(t *testing.T) {
					c, rec := relaySearchContext(chat)
					svc := &OpenAIGatewayService{cfg: rawChatCompletionsTestConfig()}
					result, err := runRelaySearchTurn(svc, rawChatCompletionsTestAccount(), c, chat, sse, model, upstream, relaySearchFailed(upstream, usage.json))
					require.Error(t, err)
					if result != nil {
						require.Equal(t, 0, result.SearchCount)
						require.Nil(t, result.Usage.ServerToolUse)
					}
					// Messages still lists the search as a block; the usage carries no count.
					require.NotContains(t, rec.Body.String(), "web_search_requests")
					if !sse && usage.json == "" {
						var failover *UpstreamFailoverError
						require.True(t, errors.As(err, &failover), "retried on another account: %v", err)
						require.Nil(t, result)
						require.Empty(t, rec.Body.String())
					}
				})
			}
		}
	}
}

func TestRelaysSearchCount(t *testing.T) {
	relay := rawChatCompletionsTestAccount()
	grok := healthyGrokOAuthGatewayTestAccount(9992, "synthetic-token")
	require.True(t, relaysSearchCount(relay, "gemini-3.8-flash", "ultra/gemini-3.8-flash-medium"))
	require.False(t, relaysSearchCount(relay, "gpt-6-sol", "gpt-6-sol"))
	require.False(t, relaysSearchCount(relay))
	require.False(t, relaysSearchCount(nil, "gemini-3.8-flash"))
	// Grok's searches are this ledger's, whatever the model is called.
	require.False(t, relaysSearchCount(grok, "grok-4.7"))
	require.False(t, relaysSearchCount(grok, "gemini-3.8-flash"))
	var answered apicompat.ResponsesResponse
	require.NoError(t, json.Unmarshal([]byte(`{"id":"resp_search","status":"completed","output":[`+relaySearchMessage+`,`+relaySearchItem("0")+`,`+relaySearchItem("1")+`]}`), &answered))
	require.Equal(t, 2, relayedSearchCount(relay, &answered, "gemini-3.8-flash"))
	require.Equal(t, 0, relayedSearchCount(relay, &answered, "gpt-6-sol"))
	require.Equal(t, 0, relayedSearchCount(grok, &answered, "gemini-3.8-flash"))
	require.Equal(t, 2, grokResponseSearchCount(grok, &answered))
	require.Equal(t, 0, relayedSearchCount(relay, nil, "gemini-3.8-flash"))
}

// A turn cut short by the output limit still ended with usage, and its
// searches ran: the caller is told of them as of a completed one.
func TestGeminiRelaySearchCountOfATurnTheOutputLimitCut(t *testing.T) {
	model, upstream := "gemini-3.8-flash", "gemini-3.8-flash-medium"
	final := `{"id":"resp_search","object":"response","model":"` + upstream + `","status":"incomplete","incomplete_details":{"reason":"max_output_tokens"},"output":[` + relaySearchMessage + `,` + relaySearchItem("0") + `],"usage":{"input_tokens":100,"output_tokens":20,"total_tokens":120}}`
	body := relaySearchEvent(`{"type":"response.created","response":{"id":"resp_search","model":"`+upstream+`"}}`) +
		relaySearchEvent(`{"type":"response.output_text.delta","item_id":"msg_1","output_index":0,"content_index":0,"delta":"grounded answer"}`) +
		relaySearchEvent(`{"type":"response.output_item.done","output_index":0,"item":`+relaySearchMessage+`}`) +
		relaySearchEvent(`{"type":"response.output_item.done","output_index":1,"item":`+relaySearchItem("0")+`}`) +
		relaySearchEvent(`{"type":"response.incomplete","response":`+final+`}`)
	for _, chat := range []bool{true, false} {
		for _, sse := range []bool{true, false} {
			t.Run(relaySearchName("gemini", chat, sse), func(t *testing.T) {
				c, rec := relaySearchContext(chat)
				svc := &OpenAIGatewayService{cfg: rawChatCompletionsTestConfig()}
				result, err := runRelaySearchTurn(svc, rawChatCompletionsTestAccount(), c, chat, sse, model, upstream, body)
				require.NoError(t, err)
				require.Equal(t, 0, result.SearchCount)
				require.Nil(t, result.Usage.ServerToolUse)
				told := int64(0)
				eachRelaySearchPayload(rec, sse, func(data []byte) {
					if n := gjson.GetBytes(data, "usage.server_tool_use.web_search_requests").Int(); n > told {
						told = n
					}
				})
				require.Equal(t, int64(1), told, "search count told to the caller")
			})
		}
	}
}
