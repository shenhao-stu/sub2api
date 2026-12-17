package service

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/netip"
	"net/url"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
)

func DeepSeekToolModel(path string) string {
	switch path {
	case "/v1/tools/search":
		return "deepseek-tools-search"
	case "/v1/tools/fetch":
		return "deepseek-tools-fetch"
	}
	return ""
}

// Only the upstream provider fetches a supplied page. Its URL is payload data,
// never a transport destination or a source of authentication headers.
func ValidateDeepSeekToolBody(model string, body []byte) error {
	var raw map[string]json.RawMessage
	if len(body) > 64<<10 || json.Unmarshal(body, &raw) != nil || raw == nil {
		return errors.New("invalid tool request")
	}
	delete(raw, "model")
	var text string
	switch model {
	case "deepseek-tools-search":
		if json.Unmarshal(raw["query"], &text) != nil || strings.TrimSpace(text) == "" {
			return errors.New("query is required")
		}
		if utf8.RuneCountInString(text) > 10000 {
			return errors.New("query exceeds 10000 characters")
		}
		delete(raw, "query")
		if v, ok := raw["ori_question"]; ok {
			if string(bytes.TrimSpace(v)) != "null" && (json.Unmarshal(v, &text) != nil || len(text) == 0 || utf8.RuneCountInString(text) > 10000) {
				return errors.New("invalid original question")
			}
			delete(raw, "ori_question")
		}
		if v, ok := raw["localization"]; ok {
			if json.Unmarshal(v, &text) != nil {
				return errors.New("invalid localization IP")
			}
			if text != "" {
				if _, err := netip.ParseAddr(text); err != nil {
					return errors.New("invalid localization IP")
				}
			}
			delete(raw, "localization")
		}
		if v, ok := raw["count"]; ok {
			var n int
			if json.Unmarshal(v, &n) != nil || n < 1 || n > 50 {
				return errors.New("count must be between 1 and 50")
			}
			delete(raw, "count")
		}
		if v, ok := raw["need_content"]; ok {
			if string(bytes.TrimSpace(v)) != "true" && string(bytes.TrimSpace(v)) != "false" {
				return errors.New("need_content must be a boolean")
			}
			delete(raw, "need_content")
		}
	case "deepseek-tools-fetch":
		if json.Unmarshal(raw["url"], &text) != nil || len(text) > 8192 {
			return errors.New("invalid page URL")
		}
		u, err := url.ParseRequestURI(text)
		if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Hostname() == "" || u.User != nil {
			return errors.New("a public HTTP or HTTPS URL without user information is required")
		}
		delete(raw, "url")
	default:
		return errors.New("unknown tool")
	}
	if len(raw) != 0 {
		return errors.New("unsupported tool request field")
	}
	return nil
}

func (s *OpenAIGatewayService) ForwardDeepSeekTool(ctx context.Context, c *gin.Context, a *Account, model string, body []byte) (*OpenAIForwardResult, error) {
	if a.Platform != PlatformDeepseek || a.Type != AccountTypeAPIKey || DeepSeekToolModel(c.FullPath()) != model || !a.IsModelSupported(model) {
		return nil, errors.New("tool is unavailable for this account")
	}
	base, err := s.validateUpstreamBaseURL(a.GetCNProtocolBaseURL(APIProtocolChatCompletions))
	if err != nil || !strings.HasPrefix(base, "https://") {
		return nil, errors.New("tool account requires a verified HTTPS endpoint")
	}
	if err := rejectDisabledModels(c, s.cfg, model, model); err != nil {
		return nil, err
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(body, &fields); err != nil {
		return nil, err
	}
	delete(fields, "model")
	wire, err := json.Marshal(fields)
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, buildOpenAIEndpointURL(base, c.FullPath()), bytes.NewReader(wire))
	if err != nil {
		return nil, err
	}
	token, _, err := s.GetAccessToken(ctx, a)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	proxy := ""
	if a.ProxyID != nil && a.Proxy != nil {
		proxy = a.Proxy.URL()
	}
	SetActualOpenAIUpstreamEndpoint(c, c.FullPath())
	SetOpsUpstreamModel(c, model)
	started := time.Now()
	defer func() { SetOpsLatencyMs(c, OpsUpstreamLatencyMsKey, time.Since(started).Milliseconds()) }()
	res, err := s.doOpenAIUpstream(req, proxy, a)
	if err != nil {
		return nil, err
	}
	defer res.Body.Close()
	data, err := ReadUpstreamResponseBody(res.Body, s.cfg, c, openAITooLargeError)
	if err != nil {
		return nil, err
	}
	if res.StatusCode != http.StatusOK {
		return nil, writeDeepSeekToolError(c, a, model, res, data, time.Since(started))
	}
	billable, err := deepSeekToolResult(model, data)
	if err != nil {
		return nil, err
	}
	c.Data(http.StatusOK, "application/json", data)
	if !billable {
		return nil, nil
	}
	return &OpenAIForwardResult{RequestID: strings.TrimSpace(res.Header.Get("x-request-id")), UpstreamHeaders: res.Header, Model: model, UpstreamModel: model, Duration: time.Since(started), WebSearchCalls: 1}, nil
}

func deepSeekToolResult(model string, data []byte) (bool, error) {
	var obj struct {
		Results *[]struct{ URL string }
		Content *string
		Error   json.RawMessage
	}
	if json.Unmarshal(data, &obj) == nil && len(obj.Error) == 0 {
		switch model {
		case "deepseek-tools-search":
			if obj.Results != nil {
				for _, r := range *obj.Results {
					if strings.TrimSpace(r.URL) == "" {
						return false, errors.New("invalid search result")
					}
				}
				return len(*obj.Results) > 0, nil
			}
		case "deepseek-tools-fetch":
			if obj.Content != nil {
				return strings.TrimSpace(*obj.Content) != "", nil
			}
		}
	}
	return false, fmt.Errorf("invalid %s result from provider", model)
}

// Only classify confirmed target failures as request scoped. A bare 404
// can instead mean that the provider lost its /tools/fetch route.
var errDeepSeekToolScoped = errors.New("DeepSeek tool outcome unrelated to account health")

func writeDeepSeekToolError(c *gin.Context, a *Account, model string, res *http.Response, data []byte, elapsed time.Duration) error {
	status := res.StatusCode
	if status < 400 || status > 599 {
		status = http.StatusBadGateway
	}
	kind, code, msg := "upstream_error", "deepseek_tool_upstream_error", "DeepSeek tool service returned an unexpected response."
	scoped := false
	switch status {
	case http.StatusNotFound:
		var reply struct {
			Error struct{ Code, Type, Message string }
		}
		if model == "deepseek-tools-fetch" && json.Unmarshal(data, &reply) == nil &&
			(reply.Error.Code == "not_found_error" || reply.Error.Type == "not_found_error") &&
			strings.HasPrefix(strings.ToLower(strings.TrimSpace(reply.Error.Message)), "failed to fetch url") {
			kind, code, msg = "not_found_error", "deepseek_fetch_unavailable", "No usable content could be retrieved from the target page. Check the URL or choose another public page."
			MarkOpsRequestScopedError(c, kind)
			scoped = true
		} else {
			code, msg = "deepseek_tool_not_found", "DeepSeek tool resource was not found. Check the provider endpoint."
		}
	case http.StatusTooManyRequests:
		kind, code, msg = "rate_limit_error", "deepseek_tool_rate_limited", "DeepSeek tool requests are temporarily limited. Wait before trying again."
		scoped = true
	case http.StatusGatewayTimeout, http.StatusRequestTimeout:
		code, msg = "deepseek_tool_timeout", "DeepSeek tool timed out. Try later or choose a different source."
		scoped = true
	case http.StatusBadRequest, http.StatusUnprocessableEntity:
		kind, code, msg = "invalid_request_error", "deepseek_tool_invalid_request", "DeepSeek rejected the tool arguments. Check the supplied fields."
		scoped = true
	case http.StatusUnauthorized, http.StatusForbidden:
		code, msg = "deepseek_tool_access_denied", "DeepSeek tool access was denied by the provider."
	case http.StatusPaymentRequired:
		code, msg = "deepseek_tool_billing", "DeepSeek tool service has a provider billing issue."
	}
	// Never propagate arbitrary upstream messages, target URLs or headers.
	if wait := strings.TrimSpace(res.Header.Get("Retry-After")); wait != "" && (status == 429 || status == 503) {
		if n, err := strconv.ParseUint(wait, 10, 32); err == nil {
			c.Header("Retry-After", strconv.FormatUint(n, 10))
		} else if t, err := http.ParseTime(wait); err == nil {
			c.Header("Retry-After", t.UTC().Format(http.TimeFormat))
		}
	}
	var rid string
	if id, err := uuid.Parse(res.Header.Get("X-Request-Id")); err == nil {
		rid = id.String()
	}
	SetOpsUpstreamError(c, res.StatusCode, msg, code)
	pid, pname := opsUpstreamProxyAttribution(a)
	appendOpsUpstreamError(c, OpsUpstreamErrorEvent{Platform: a.Platform, AccountID: a.ID, ProxyID: pid, ProxyName: pname,
		UpstreamStatusCode: res.StatusCode, UpstreamRequestID: rid, Kind: "http_error", DurationMs: elapsed.Milliseconds(), Stage: "deepseek_tool", Reason: code, Message: msg})
	c.AbortWithStatusJSON(status, gin.H{"error": gin.H{"type": kind, "code": code, "message": msg}})
	if scoped {
		return fmt.Errorf("%w: %s (%d)", errDeepSeekToolScoped, code, status)
	}
	return fmt.Errorf("tool provider returned %s (%d)", code, status)
}
