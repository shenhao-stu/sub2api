package service

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/pkg/logger"
	"github.com/Wei-Shaw/sub2api/internal/pkg/openai"
	"github.com/Wei-Shaw/sub2api/internal/pkg/xai"
	"github.com/Wei-Shaw/sub2api/internal/util/responseheaders"
	"github.com/gin-gonic/gin"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
	"go.uber.org/zap"
)

// openaiCCRawAllowedHeaders 是 CC 直转路径专用的客户端 header 透传白名单。
//
// **关键**：不能复用 openaiAllowedHeaders——后者含 Codex 客户端专属 header
// （originator / session_id / x-codex-turn-state / x-codex-turn-metadata / conversation_id），
// 这些在 ChatGPT OAuth 上游是必需的，但透传给 DeepSeek/Kimi/GLM 等第三方
// OpenAI 兼容上游会造成：
//   - 完全忽略（多数友好厂商）——隐性污染上游统计
//   - 400 "unknown parameter"（严格上游）——可见错误
//
// 这里仅放行通用 HTTP header；content-type / authorization / accept 由上下文
// 显式设置，不依赖透传。
//
// 参见决策记录：
// pensieve/short-term/maxims/dont-reuse-shared-headers-whitelist-across-different-upstream-trust-domains
var openaiCCRawAllowedHeaders = map[string]bool{
	"accept-language": true,
	"user-agent":      true,
}

// forwardAsRawChatCompletions 直转客户端的 Chat Completions 请求到上游
// `{base_url}/v1/chat/completions`，**不**做 CC↔Responses 协议转换。
//
// 适用场景：account.platform=openai && account.type=apikey && 上游已被探测确认
// 不支持 /v1/responses 端点（如 GLM/Qwen 等第三方 OpenAI 兼容上游）；CN 供应商
// 固定 chat_completions 协议也走此路径。
//
// 与 ForwardAsChatCompletions 的关键差异：
//
//   - 不调用 apicompat.ChatCompletionsToResponses，body 仅做模型 ID 改写
//   - 上游 URL 拼到 /v1/chat/completions 而非 /v1/responses
//   - 流式响应 SSE 直接透传给客户端（上游 chunk 已是 CC 格式）
//   - 非流式响应 JSON 直接透传，仅按需提取 usage
//   - 不应用 codex OAuth transform（APIKey 路径无 OAuth）
//   - 不注入 prompt_cache_key（OAuth 专属机制）
//
// 调用入口：openai_gateway_chat_completions.go::ForwardAsChatCompletions
// 在函数顶部按 openai_compat.ShouldUseResponsesAPI 分流。
func (s *OpenAIGatewayService) forwardAsRawChatCompletions(
	ctx context.Context,
	c *gin.Context,
	account *Account,
	body []byte,
	defaultMappedModel string,
) (*OpenAIForwardResult, error) {
	return s.forwardAsRawChatCompletionsWithStartTime(ctx, c, account, body, defaultMappedModel, time.Now())
}

func (s *OpenAIGatewayService) forwardAsRawChatCompletionsWithStartTime(
	ctx context.Context,
	c *gin.Context,
	account *Account,
	body []byte,
	defaultMappedModel string,
	startTime time.Time,
) (*OpenAIForwardResult, error) {

	if err := s.CheckGrokRefusalSession(ctx, c, account, body); err != nil {
		return nil, err
	}
	// 1. Parse minimal fields needed for routing/billing
	originalModel := gjson.GetBytes(body, "model").String()
	if originalModel == "" {
		writeChatCompletionsError(c, http.StatusBadRequest, "invalid_request_error", "model is required")
		return nil, fmt.Errorf("missing model in request")
	}
	clientStream := gjson.GetBytes(body, "stream").Bool()

	// 2. Resolve model mapping (same as ForwardAsChatCompletions)
	billingModel := resolveOpenAIForwardModel(account, originalModel, defaultMappedModel)
	upstreamModel := normalizeOpenAIModelForUpstream(account, billingModel)
	if err := rejectDisabledModels(c, s.cfg, originalModel, billingModel, upstreamModel); err != nil {
		return nil, err
	}
	if err := validateGPT61CompatRequest(body, upstreamModel); err != nil {
		writeChatCompletionsError(c, http.StatusBadRequest, "invalid_request_error", err.Error())
		return nil, err
	}
	SetOpsUpstreamModel(c, upstreamModel)
	grokCacheIdentity := ""
	if account.Platform == PlatformGrok {
		// Resolve before image bridging or other body rewrites so the fallback is
		// anchored to the client's stable conversation prefix.
		grokCacheIdentity = resolveGrokCacheIdentity(c, body, "", upstreamModel)
	}
	if openai.RequiresResponsesForToolCalls(upstreamModel) && (len(gjson.GetBytes(body, "tools").Array()) > 0 || len(gjson.GetBytes(body, "functions").Array()) > 0) {
		err := fmt.Errorf("%s requires Responses for tool calls; this account only supports Chat Completions", normalizeKnownOpenAICodexModel(upstreamModel))
		writeChatCompletionsError(c, http.StatusBadRequest, "invalid_request_error", err.Error())
		return nil, err
	}
	if openai.IsGPT6SolOrLunaModelSpelling(upstreamModel) && (len(gjson.GetBytes(body, "tools").Array()) > 0 || len(gjson.GetBytes(body, "functions").Array()) > 0) && gjson.GetBytes(body, "reasoning_effort").String() != "none" {
		err := fmt.Errorf("%s requires Responses for tool calls with reasoning; this account only supports Chat Completions. Use reasoning_effort=none or a Responses-capable account", upstreamModel)
		writeChatCompletionsError(c, http.StatusBadRequest, "invalid_request_error", err.Error())
		return nil, err
	}
	// 3. Rewrite model in body (no protocol conversion)
	upstreamBody := body
	if upstreamModel != originalModel {
		upstreamBody = ReplaceModelInBody(body, upstreamModel)
	}
	if normalizedBody, normalized := NormalizeGLMOpenAIReasoningEffort(upstreamBody, upstreamModel); normalized {
		upstreamBody = normalizedBody
	}
	if cappedBody, changed, policyErr := enforceOpenAIGPT63PersistentCeilingFromContext(ctx, account, upstreamModel, upstreamBody); policyErr != nil {
		if IsReasoningEffortPolicyDenied(policyErr) {
			MarkOpsClientBusinessLimited(c, OpsClientBusinessLimitedReasonLocalPolicyDenied)
			writeChatCompletionsError(c, http.StatusForbidden, "permission_error", policyErr.Error())
		}
		return nil, policyErr
	} else if changed {
		upstreamBody = cappedBody
	}

	// 4. Apply OpenAI fast policy on the CC body
	if openai.GPT63ModelID(upstreamModel) != "" {
		normalized, _, err := normalizeGPT6ResponsesSampling(upstreamBody, upstreamModel)
		if err != nil {
			return nil, err
		}
		upstreamBody = normalized
	}
	updatedBody, policyErr := s.applyOpenAIFastPolicyToBody(ctx, account, upstreamModel, upstreamBody)
	if policyErr != nil {
		var blocked *OpenAIFastBlockedError
		if errors.As(policyErr, &blocked) {
			MarkOpsClientBusinessLimited(c, OpsClientBusinessLimitedReasonLocalPolicyDenied)
			writeChatCompletionsError(c, http.StatusForbidden, "permission_error", blocked.Message)
		}
		return nil, policyErr
	}
	upstreamBody = updatedBody
	// Keep the final outbound tier separate from the observed response tier so
	// usage recording can apply the selected credential's response contract.
	serviceTier := extractOpenAIServiceTierFromBody(upstreamBody)
	if account.Platform == PlatformGrok {
		strippedBody, stripErr := stripRedundantGrokChatViewImageTool(upstreamBody)
		if stripErr != nil {
			return nil, fmt.Errorf("strip redundant Grok Chat view_image tool: %w", stripErr)
		}
		upstreamBody = strippedBody
		if upstreamModel == "grok-4.7" || upstreamModel == "grok-4.6" {
			upstreamBody, stripErr = fitGrokTinyChatImages(upstreamBody, upstreamModel)
			if stripErr != nil {
				return nil, fmt.Errorf("normalize Grok raw Chat images: %w", stripErr)
			}
		}
	}

	targetURL, err := s.rawChatCompletionsURL(account)
	if err != nil {
		return nil, err
	}
	officialGrok := account.IsGrok() && xai.IsOfficialBaseURL(targetURL)
	if account.IsGrok() {
		upstreamBody, err = normalizeGrokChatReasoningEffort(upstreamBody, upstreamModel)
		if err != nil {
			return nil, fmt.Errorf("normalize Grok chat reasoning effort: %w", err)
		}
		if err := validatePublicGrokChatReasoningEffort(c, targetURL, upstreamModel, gjson.GetBytes(upstreamBody, "reasoning_effort").String()); err != nil {
			return nil, err
		}
	}

	// Grok Composer does not accept image_url parts directly, but Grok Build
	// can describe the images first. Bridge only this exact failure mode.
	token, tokenKind, err := s.getRequestCredential(ctx, c, account)
	if err != nil {
		return nil, err
	}
	if strings.TrimSpace(token) == "" {
		return nil, fmt.Errorf("account %d missing %s credential", account.ID, tokenKind)
	}

	var bridgeUsage OpenAIUsage
	if account.Platform == PlatformGrok {
		bridgedBody, usage, bridged, bridgeErr := s.bridgeGrokComposerImageInputs(ctx, c, account, upstreamBody, token)
		if bridgeErr != nil {
			var failoverErr *UpstreamFailoverError
			if !errors.As(bridgeErr, &failoverErr) && c != nil && c.Writer != nil && OpenAIImagesJSONKeepaliveAdjustedWrittenSize(c) < 0 {
				writeChatCompletionsError(c, http.StatusBadGateway, "upstream_error", bridgeErr.Error())
			}
			return nil, bridgeErr
		}
		if bridged {
			upstreamBody = bridgedBody
			addOpenAIUsage(&bridgeUsage, usage)
		}
	}

	if clientStream {
		var usageErr error
		upstreamBody, usageErr = ensureOpenAIChatStreamUsage(upstreamBody)
		if usageErr != nil {
			return nil, fmt.Errorf("enable stream usage: %w", usageErr)
		}
	}
	if account.Platform == PlatformGrok {
		upstreamBody, err = stripGrokChatPromptCacheKey(upstreamBody)
		if err != nil {
			return nil, fmt.Errorf("remove Responses-only Grok prompt cache key: %w", err)
		}
		upstreamBody, err = sanitizeGrokUnsupportedFields(upstreamBody)
		if err != nil {
			return nil, fmt.Errorf("sanitize Grok unsupported fields: %w", err)
		}
	}
	upstreamBody = applyRawChatCompletionsReasoningCompatRequest(account, upstreamModel, upstreamBody)
	upstreamBody = clampOllamaCloudUpstreamMaxTokens(account, upstreamBody)

	logger.L().Debug("openai chat_completions raw: forwarding without protocol conversion",
		zap.Int64("account_id", account.ID),
		zap.String("original_model", originalModel),
		zap.String("billing_model", billingModel),
		zap.String("upstream_model", upstreamModel),
		zap.Bool("stream", clientStream),
	)

	// 5. Build and send upstream request via the shared CC pipeline
	if account.IsGrok() {
		stopUnsupported := officialGrok && xai.ResolveGrokTextResponsesModelID(upstreamModel) == "grok-4.7"
		upstreamBody, err = normalizeGrokChatStop(upstreamBody, stopUnsupported)
		if err != nil {
			return nil, fmt.Errorf("normalize Grok chat stop: %w", err)
		}
		if officialGrok {
			upstreamBody, err = normalizeGrokChatMessageNames(upstreamBody)
			if err != nil {
				return nil, fmt.Errorf("normalize Grok chat message names: %w", err)
			}
		}
	}
	upstreamBody, err = normalizeStrictChatDeveloperRoles(account, targetURL, upstreamBody)
	if err != nil {
		writeChatCompletionsError(c, http.StatusBadRequest, "invalid_request_error", err.Error())
		return nil, err
	}
	SetActualOpenAIUpstreamEndpoint(c, grokChatRawEndpoint)
	customUA := account.GetOpenAIUserAgent()
	if customUA == "" && account.IsGrokOAuth() {
		customUA = defaultGrokUpstreamUserAgent()
	}
	// Record the final provider-normalized effort, so usage and pricing match
	// the outbound request (for example GLM xhigh is forwarded as max).
	reasoningEffort := extractOpenAIReasoningEffortFromBody(upstreamBody, upstreamModel, billingModel, originalModel)
	reasoningEffort = ApplyThinkingEnabledFallback(reasoningEffort, upstreamBody, upstreamModel)
	if clientStream && s.cfg != nil {
		// Receipt negotiation is known before dispatch and must precede any
		// heartbeat that can commit the downstream response headers.
		writeChatReceiptAck(c)
		stopKeepalive := resumeOpenAIChatSSEKeepalive(c, time.Duration(s.cfg.Gateway.StreamKeepaliveInterval)*time.Second)
		defer stopKeepalive()
	}
	resp, err := s.sendCCUpstreamRequest(ctx, c, account, targetURL, upstreamBody, clientStream, token, customUA, grokCacheIdentity)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()

	// 7. Handle error response with failover
	if resp.StatusCode >= 400 {
		respBody, upstreamMsg, complete := s.readOpenAIUpstreamErrorWithCompleteness(resp)
		if result, meteredErr := s.handleMeteredOpenAIHTTPError(ctx, c, account, resp, respBody, upstreamBody, originalModel, billingModel, upstreamModel, clientStream, startTime); result != nil {
			observeChatHTTPErrorReceipt(c, respBody, resp.StatusCode, result)
			return result, meteredErr
		}

		if account.Platform == PlatformGrok {
			rejected := grokStandbyChatRejected(account, upstreamModel, resp.StatusCode, resp.Header, respBody, complete)
			failover := !rejected && s.shouldFailoverGrokUpstreamError(resp.StatusCode, respBody)
			kind := "http_error"
			if failover {
				kind = "failover"
			}
			appendOpsUpstreamError(c, OpsUpstreamErrorEvent{
				ProxyID:            opsUpstreamProxyID(account),
				ProxyName:          opsUpstreamProxyName(account),
				Platform:           account.Platform,
				AccountID:          account.ID,
				AccountName:        account.Name,
				UpstreamStatusCode: resp.StatusCode,
				UpstreamRequestID:  firstNonEmpty(resp.Header.Get("x-request-id"), resp.Header.Get("xai-request-id")),
				Kind:               kind,
				Message:            upstreamMsg,
			})
			if rejected {
				setOpsUpstreamError(c, resp.StatusCode, openAIUpstreamClientErrorFallbackMessage, "")
				writeOpenAIErrorFields(c, openAIClientErrorFields{Type: "upstream_error", Code: "upstream_request_rejected", Message: openAIUpstreamClientErrorFallbackMessage, StatusCode: resp.StatusCode}, false)
				return nil, fmt.Errorf("%w: standby chat request rejected (HTTP 502)", errGrokRequestScoped)
			}
			s.handleGrokUnmeteredTextHTTPError(withGrokTeamRateLimitModel(ctx, upstreamModel), account, resp.StatusCode, resp.Header, respBody)
			if failover {
				retryable, retryDelay, retryDeadline, retryMax := grokSameAccountRetryMetadata(account, resp.StatusCode, respBody)
				return nil, &UpstreamFailoverError{
					StatusCode:               resp.StatusCode,
					ResponseBody:             respBody,
					ResponseHeaders:          resp.Header.Clone(),
					RetryableOnSameAccount:   retryable,
					RequestScopedTransient:   retryable && resp.StatusCode == http.StatusTooManyRequests,
					SameAccountRetryDelay:    retryDelay,
					SameAccountRetryDeadline: retryDeadline,
					SameAccountRetryMax:      retryMax,
				}
			}
			return s.handleChatCompletionsErrorResponse(resp, c, account, billingModel)
		}
		if foErr := s.failoverOpenAIUpstreamHTTPError(ctx, c, account, resp, respBody, upstreamMsg, upstreamModel); foErr != nil {
			return nil, foErr
		}
		return s.handleChatCompletionsErrorResponse(resp, c, account, billingModel)
	}

	if account.Platform == PlatformGrok {
		s.updateGrokUsageFromResponse(withGrokTeamRateLimitModel(ctx, upstreamModel), account, resp.Header, resp.StatusCode)
	}

	// 8. Forward response
	var result *OpenAIForwardResult
	var forwardErr error
	if clientStream {
		result, forwardErr = s.streamRawChatCompletions(c, resp, account, originalModel, billingModel, upstreamModel, reasoningEffort, serviceTier, startTime, len(body))
	} else {
		result, forwardErr = s.bufferRawChatCompletions(c, resp, account, originalModel, billingModel, upstreamModel, reasoningEffort, serviceTier, startTime)
	}
	if result != nil {
		addOpenAIUsage(&result.Usage, bridgeUsage)
		result.UpstreamEndpoint = grokChatRawEndpoint
	}
	return result, forwardErr
}

func (s *OpenAIGatewayService) rawChatCompletionsURL(account *Account) (string, error) {
	if account.Platform == PlatformGrok {
		targetURL, err := buildGrokChatCompletionsURL(account, s.cfg, s.settingService)
		if err != nil {
			return "", fmt.Errorf("invalid grok base_url: %w", err)
		}
		return targetURL, nil
	}

	return s.openAIChatCompletionsTargetURL(account)
}

// streamRawChatCompletions 透传上游 CC SSE 流到客户端，并提取 usage（包括
// 末尾 [DONE] 之前的 chunk 中的 usage 字段，按 OpenAI CC 协议）。
//
// usage 字段仅在客户端请求 stream_options.include_usage=true 时出现于上游响应中。
// 网关会对上游强制打开 include_usage 以保证计费完整，并原样向下游透传 usage，
// 让级联代理或下游计费系统也能拿到完整用量。
func (s *OpenAIGatewayService) streamRawChatCompletions(
	c *gin.Context,
	resp *http.Response,
	account *Account,
	originalModel string,
	billingModel string,
	upstreamModel string,
	reasoningEffort *string,
	serviceTier *string,
	startTime time.Time,
	requestBodyLen int,
) (*OpenAIForwardResult, error) {
	observer := upstreamResponseModelObserverFromContext(c)
	if observer == nil {
		observer = beginUpstreamResponseModelObservation(c)
	}
	requestID := resp.Header.Get("x-request-id")
	finishDrain := boundDisconnectedResponseDrain(c.Request.Context(), resp.Body)
	defer finishDrain()
	writeStreamHeaders := s.newStreamHeaderWriter(c, resp.Header)
	// Transfer sole writer ownership from the header-wait heartbeat to this
	// stream loop. Heartbeat bytes stay excluded from semantic-output checks.
	StopOpenAICompactSSEKeepaliveCommitted(c)
	keepaliveInterval := time.Duration(0)
	if s.cfg != nil {
		keepaliveInterval = time.Duration(s.cfg.Gateway.StreamKeepaliveInterval) * time.Second
	}
	lastWriteAt := time.Now()
	downstreamFrameOpen := false

	var usage OpenAIUsage
	var firstTokenMs *int
	clientDisconnected := false
	clientOutputStarted := false
	flushPending := false
	flushToClient := func() {
		if flushPending && !clientDisconnected && clientOutputStarted {
			c.Writer.Flush()
			lastWriteAt = time.Now()
		}
		flushPending = false
	}
	streamInterval := anthropicNativeStreamInterval(s.cfg)
	var streamReader io.Reader = resp.Body
	// With heartbeats the scanner runs in a separate goroutine. Leave writes
	// to the event loop in that case so the response writer has one owner.
	if keepaliveInterval <= 0 && streamInterval <= 0 {
		streamReader = &flushBeforeUpstreamRead{r: resp.Body, flush: flushToClient}
	}
	scanner := s.newUpstreamSSEScanner(streamReader)
	pendingLines := make([]string, 0, 8)
	refusalDetector := newOpenAIChatSilentRefusalDetector(requestBodyLen)
	var terminal openAIRawStreamTerminalState
	gemini := newGeminiChatDelivery(originalModel, upstreamModel)
	var geminiPending []string
	geminiPendingBytes := 0
	var grokPrefix *openAIChatSilentRefusalDetector
	if account.IsGrok() {
		// Role/event prefixes are not generated output. Hold them so a later
		// explicit capacity/throttle rejection can use the existing bounded failover.
		grokPrefix = newOpenAIChatSilentRefusalDetector(openAISilentRefusalMinRequestBodyBytes)
	}
	grokPrefixBytes := 0
	var grokRejectionPayload []byte
	grokOutputAfterFailure := false
	grokSawMeter := false
	grokUncertainPrefix := false
	var grokReceiptBeforeFailure *chatReceiptCapture

	writeLine := func(line string) {
		if clientDisconnected {
			return
		}
		grokPrefixOverflow := grokPrefix != nil && grokPrefixBytes+len(line)+1 > 64*1024
		if !clientOutputStarted && grokPrefix != nil && !grokPrefix.ShouldReleaseClientOutput() && !grokPrefixOverflow {
			pendingLines = append(pendingLines, line)
			grokPrefixBytes += len(line) + 1
			return
		}
		if gemini.empty() {
			// Only a role/usage/terminal prefix is withheld. Bound it without
			// dropping usage: counters are parsed before any output decisions.
			if !gemini.prefixOverflow && geminiPendingBytes+len(line)+1 <= 64*1024 {
				geminiPending = append(geminiPending, line)
				geminiPendingBytes += len(line) + 1
			} else {
				gemini.prefixOverflow = true
				geminiPending = nil
			}
			return
		}
		if len(geminiPending) > 0 {
			pendingLines = append(pendingLines, geminiPending...)
			geminiPending = nil
		}
		if !clientOutputStarted && !gemini.enabled && !grokPrefixOverflow && !refusalDetector.ShouldReleaseClientOutput() {
			pendingLines = append(pendingLines, line)
			return
		}
		if !clientOutputStarted {
			writeStreamHeaders()
			for _, pending := range pendingLines {
				if _, werr := c.Writer.WriteString(pending + "\n"); werr != nil {
					clientDisconnected = true
					logger.L().Debug("openai chat_completions raw: client disconnected, continuing to drain upstream for billing",
						zap.Error(werr),
						zap.String("request_id", requestID),
					)
					return
				}
			}
			pendingLines = pendingLines[:0]
			clientOutputStarted = true
		}
		if _, werr := c.Writer.WriteString(line + "\n"); werr != nil {
			clientDisconnected = true
			logger.L().Debug("openai chat_completions raw: client disconnected, continuing to drain upstream for billing",
				zap.Error(werr),
				zap.String("request_id", requestID),
			)
		}
	}

	handleLine := func(line string) {
		refusalDetector.ObserveSSELine(line)
		if payload, ok := extractOpenAISSEDataLine(line); ok {
			if grokPrefix != nil {
				meter := gjson.Get(payload, "usage")
				grokSawMeter = grokSawMeter || (meter.Exists() && meter.Type != gjson.Null)
			}
			gemini.observe([]byte(payload))
			trimmedPayload := strings.TrimSpace(payload)
			if trimmedPayload != "[DONE]" {
				observer.ObserveOpenAI([]byte(payload), strings.TrimSpace(gjson.Get(payload, "type").String()))
				usageOnlyChunk := isOpenAIChatUsageOnlyStreamChunk(payload)
				if u := extractCCStreamUsage(payload); u != nil {
					if openAIUsageHasTokens(u) || !openAIUsageHasTokens(&usage) {
						usage = applyKimiCacheWriteHeaders(c, resp.Header, *u, []byte(payload))
					}
				}
				if firstTokenMs == nil && !usageOnlyChunk {
					elapsed := int(time.Since(startTime).Milliseconds())
					firstTokenMs = &elapsed
				}
			}
			if failure := grokRawChatRejectionPayload(account, []byte(payload)); len(failure) > 0 && len(grokRejectionPayload) == 0 {
				grokRejectionPayload = failure
				if capture := chatReceiptFromContext(c.Request.Context()); capture != nil {
					snapshot := *capture
					grokReceiptBeforeFailure = &snapshot
					capture.status = http.StatusTooManyRequests
				}
			}
			if len(grokRejectionPayload) > 0 {
				// Drain the stream for late usage without replaying or emitting a
				// second synthetic EOF error. Unexpected later output also forbids replay.
				grokOutputAfterFailure = grokOutputAfterFailure || len(gjson.Get(payload, "choices").Array()) > 0
				observeRawChatReceipt(c, []byte(payload), true)
				return
			}
			terminal.ObserveDataLine(trimmedPayload)
			if grokPrefix != nil {
				if trimmedPayload != "[DONE]" && (!gjson.Valid(payload) || !gjson.Get(payload, "choices").IsArray()) {
					grokUncertainPrefix = true
				}
				grokPrefix.ObservePayload([]byte(payload))
			}
		}
		if len(grokRejectionPayload) > 0 {
			return
		}
		line = injectKimiCacheWriteSSE(c, line)
		line = applyRawChatCompletionsReasoningCompatSSELine(account, upstreamModel, line)
		line = stripEmptyChatToolCallIdentityFromSSELine(line)

		line = s.replaceModelInSSELine(line, upstreamModel, originalModel)
		if payload, ok := extractOpenAISSEDataLine(line); ok {
			observeRawChatReceipt(c, []byte(payload), true)
		}
		writeLine(line)
		if !clientDisconnected && clientOutputStarted {
			flushPending = true
			if keepaliveInterval > 0 {
				flushToClient()
			}
			downstreamFrameOpen = line != ""
		}
	}
	onKeepalive := func() {
		if c.Request.Context().Err() != nil {
			clientDisconnected = true
		}
		if clientDisconnected || terminal.sawDone || time.Since(lastWriteAt) < keepaliveInterval {
			return
		}
		writeStreamHeaders()
		comment := ": keepalive\n\n"
		if downstreamFrameOpen {
			comment = ": keepalive\n"
		}
		n, err := c.Writer.WriteString(comment)
		recordOpenAIStreamKeepaliveBytes(c, n)
		if err != nil {
			clientDisconnected = true
			return
		}
		c.Writer.Flush()
		lastWriteAt = time.Now()
	}
	var scanErr error
	if streamInterval <= 0 {
		scanErr = scanOpenAIChatLines(scanner, keepaliveInterval, handleLine, onKeepalive)
	} else {
		pump := newAnthropicNativeLinePump(scanner, streamInterval, s.cfg)
		defer pump.stop()
		var ticks <-chan time.Time
		if keepaliveInterval > 0 {
			ticker := time.NewTicker(keepaliveInterval)
			defer ticker.Stop()
			ticks = ticker.C
		}
		for {
			line, rerr := pump.nextWithHeartbeat(nil, ticks, onKeepalive)
			if rerr != nil {
				if !errors.Is(rerr, io.EOF) {
					scanErr = rerr
				}
				break
			}
			handleLine(line)
			if len(pump.events) == 0 {
				flushToClient()
			}
		}
	}
	flushToClient()

	if errors.Is(scanErr, errAnthropicNativeStreamIdle) {
		// 关闭上游连接，解除泵 goroutine 阻塞的读并归还连接池位。
		_ = resp.Body.Close()
		if terminal.Terminated() {
			// 终止信号已到、只是上游未关连接：按正常收流处理。
			scanErr = nil
		} else if !clientDisconnected {
			logger.L().Warn("openai chat_completions raw: data interval timeout",
				zap.String("request_id", requestID),
				zap.String("model", originalModel),
				zap.Duration("interval", streamInterval),
			)
			if s.rateLimitService != nil && c.Request != nil {
				s.rateLimitService.HandleStreamTimeout(c.Request.Context(), account, originalModel)
			}
		}
	}

	resultWithUsage := func() *OpenAIForwardResult {
		return &OpenAIForwardResult{
			ImageCountUnmeasured:          true,
			RequestID:                     requestID,
			UpstreamHeaders:               resp.Header,
			Usage:                         usage,
			Model:                         originalModel,
			BillingModel:                  billingModel,
			UpstreamModel:                 upstreamModel,
			UpstreamResponseModel:         observedUpstreamResponseModel(c),
			UpstreamResponseModelConflict: observedUpstreamResponseModelConflict(c),
			UpstreamResponseServiceTier:   observedUpstreamResponseServiceTier(c),
			ReasoningEffort:               reasoningEffort,
			ServiceTier:                   resolvedOpenAIUpstreamServiceTier(c, serviceTier),
			Stream:                        true,
			Duration:                      time.Since(startTime),
			FirstTokenMs:                  firstTokenMs,
		}
	}
	if len(grokRejectionPayload) > 0 {
		message := extractOpenAISSEErrorMessage(grokRejectionPayload)
		if !clientOutputStarted && !clientDisconnected && !openAIUsageHasTokens(&usage) && !grokSawMeter && !grokOutputAfterFailure && !grokUncertainPrefix && !terminal.Terminated() && scanErr == nil && c.Request.Context().Err() == nil {
			// The explicit rejection happened before generation. Its failed
			// terminal must not contaminate the next attempt's durable receipt.
			if capture := chatReceiptFromContext(c.Request.Context()); capture != nil && grokReceiptBeforeFailure != nil {
				*capture = *grokReceiptBeforeFailure
			}
			return nil, s.newOpenAIStreamFailoverErrorWithModel(c, account, false, requestID, grokRejectionPayload, message, upstreamModel, resp.Header)
		}
		s.handleOpenAIStreamTerminalAccountSideEffects(c, account, grokRejectionPayload, message, resp.Header, upstreamModel)
		s.recordOpenAIStreamUpstreamError(c, account, false, requestID, "stream_failed", grokRejectionPayload, message)
		writeOpenAIErrorFields(c, boundedOpenAIClientError(grokRejectionPayload, http.StatusTooManyRequests), clientOutputStarted, &usage)
		return resultWithUsage(), errors.New("grok upstream rejected chat stream")
	}

	if handleGrokFirstSemanticTimeout(c, account, scanErr, &usage) {
		return resultWithUsage(), scanErr
	}
	if scanErr != nil && !errors.Is(scanErr, context.Canceled) && !errors.Is(scanErr, context.DeadlineExceeded) &&
		!errors.Is(scanErr, errAnthropicNativeStreamIdle) {
		logger.L().Warn("openai chat_completions raw: stream read error",
			zap.Error(scanErr),
			zap.String("request_id", requestID),
		)
	}

	// 客户端取消/断开后上游读失败与上游截断不可区分（取消会连带取消上游请求），
	// 沿用既有语义：按已收到的用量正常收尾计费，不判为上游故障。
	clientAborted := clientDisconnected ||
		errors.Is(scanErr, context.Canceled) ||
		errors.Is(scanErr, context.DeadlineExceeded)

	// 上游在任何终止信号之前结束：连接被 reset（scanErr != nil）或干净 EOF。
	// 两者都不能再记成功——此前统一返回 nil error，把上游截断伪装成
	// `HTTP 200 + usage 0/0`，客户端收到半截回答且 Ops 侧完全无感。
	incomplete := terminal.IsTruncated(clientOutputStarted)
	if account.IsCommandCodeGo() {
		// The native adapter reports usage before validating the terminal frame.
		incomplete = scanErr != nil || !terminal.sawDone
	}
	if !clientAborted && incomplete {
		coolGrokTextStandby(account, upstreamModel)
		cause := scanErr
		if cause == nil {
			cause = ErrOpenAIUpstreamStreamTruncated
		}
		logger.L().Warn("openai chat_completions raw: upstream stream truncated before terminal chunk",
			zap.Error(cause),
			zap.String("request_id", requestID),
			zap.Int64("account_id", account.ID),
			zap.String("upstream_model", upstreamModel),
			zap.Bool("saw_sse_data", terminal.sawDataLine),
			zap.Bool("client_output_started", clientOutputStarted),
		)
		if !clientOutputStarted && !openAIUsageHasTokens(&usage) {
			// 响应头尚未提交：可以透明换号重试，客户端不会看到半截流。
			return nil, newOpenAIRawStreamTruncatedFailoverError(c, account, requestID, cause)
		}
		// 已写出语义字节：无法再 failover，改为带类型的上游错误。handler 会据此
		// 补发 SSE error 帧并把本次请求计入 SLA 失败。
		if !clientOutputStarted && openAIUsageHasTokens(&usage) {
			writeChatCompletionsErrorWithUsage(c, http.StatusBadGateway, "upstream_error", "Upstream stream ended before completion", &usage)
		}
		recordOpenAIRawStreamTruncation(c, account, requestID, cause, "http_error")
		return resultWithUsage(), newOpenAIUpstreamStreamReadError(cause)
	}
	if scanErr == nil && !clientDisconnected && gemini.empty() {
		return resultWithUsage(), gemini.reject(c, account, requestID, &usage)
	}

	if scanErr == nil && !clientDisconnected && !clientOutputStarted {
		if refusalDetector.IsSilentRefusal() {
			if openAIUsageHasTokens(&usage) {
				writeChatCompletionsErrorWithUsage(c, http.StatusBadGateway, "upstream_error", "Upstream returned an empty response", &usage)
				return resultWithUsage(), errors.New("upstream silent refusal after reported usage")
			}
			return nil, newOpenAISilentRefusalFailoverError(c, account, requestID)
		}
		if len(pendingLines) > 0 {
			writeStreamHeaders()
			for _, pending := range pendingLines {
				if _, werr := c.Writer.WriteString(pending + "\n"); werr != nil {
					clientDisconnected = true
					logger.L().Debug("openai chat_completions raw: client disconnected during final flush",
						zap.Error(werr),
						zap.String("request_id", requestID),
					)
					break
				}
			}
			if !clientDisconnected {
				c.Writer.Flush()
				clientOutputStarted = true
			}
		}
	}

	return resultWithUsage(), nil
}

// ensureOpenAIChatStreamUsage 确保 raw Chat Completions 流式请求会让上游返回 usage。
// usage 也会继续向下游透传，支持级联代理和下游计费系统。
func ensureOpenAIChatStreamUsage(body []byte) ([]byte, error) {
	updated, err := sjson.SetBytes(body, "stream_options.include_usage", true)
	if err != nil {
		return body, err
	}
	return updated, nil
}

func isOpenAIChatUsageOnlyStreamChunk(payload string) bool {
	if strings.TrimSpace(payload) == "" {
		return false
	}
	if !gjson.Get(payload, "usage").Exists() {
		return false
	}
	choices := gjson.Get(payload, "choices")
	return choices.Exists() && choices.IsArray() && len(choices.Array()) == 0
}

// extractCCStreamUsage 从单个 CC 流式 chunk 的 payload 中提取 usage 字段。
// CC 协议中 usage 仅出现在末尾 chunk（且仅当 include_usage 生效时），
// 但上游可能在多个 chunk 中重复——总是用最新值。
func extractCCStreamUsage(payload string) *OpenAIUsage {
	usageResult := gjson.Get(payload, "usage")
	if !usageResult.Exists() || !usageResult.IsObject() {
		return nil
	}
	u, ok := openAIUsageFromGJSON(usageResult)
	if !ok {
		return nil
	}
	return &u
}

// bufferRawChatCompletions 透传上游 CC 非流式 JSON 响应。
func (s *OpenAIGatewayService) bufferRawChatCompletions(
	c *gin.Context,
	resp *http.Response,
	account *Account,
	originalModel string,
	billingModel string,
	upstreamModel string,
	reasoningEffort *string,
	serviceTier *string,
	startTime time.Time,
) (*OpenAIForwardResult, error) {
	requestID := resp.Header.Get("x-request-id")

	respBody, err := ReadUpstreamResponseBody(resp.Body, s.cfg, c, nil)
	if err != nil {
		if usage := s.handleOpenAIPartialReadFailure(resp, c, respBody, err); usage != nil {
			return openAICompatMeteredResult(c, resp, *usage, originalModel, billingModel, upstreamModel, startTime), fmt.Errorf("read upstream body: %w", err)
		}
		if !errors.Is(err, ErrUpstreamResponseBodyTooLarge) {
			writeChatCompletionsError(c, http.StatusBadGateway, "api_error", "Failed to read upstream response")
		}
		return nil, fmt.Errorf("read upstream body: %w", err)
	}
	observer := upstreamResponseModelObserverFromContext(c)
	if observer == nil {
		observer = beginUpstreamResponseModelObservation(c)
	}
	observer.ObserveOpenAI(respBody, strings.TrimSpace(gjson.GetBytes(respBody, "type").String()))

	var usage OpenAIUsage
	if parsedUsage, ok := extractOpenAIUsageFromJSONBytes(respBody); ok {
		usage = applyKimiCacheWriteHeaders(c, resp.Header, parsedUsage, respBody)
	}
	result := &OpenAIForwardResult{
		ImageCountUnmeasured:          true,
		RequestID:                     requestID,
		UpstreamHeaders:               resp.Header,
		Usage:                         usage,
		Model:                         originalModel,
		BillingModel:                  billingModel,
		UpstreamModel:                 upstreamModel,
		UpstreamResponseModel:         observedUpstreamResponseModel(c),
		UpstreamResponseModelConflict: observedUpstreamResponseModelConflict(c),
		UpstreamResponseServiceTier:   observedUpstreamResponseServiceTier(c),
		ReasoningEffort:               reasoningEffort,
		ServiceTier:                   resolvedOpenAIUpstreamServiceTier(c, serviceTier),
		Stream:                        false,
		Duration:                      time.Since(startTime),
	}
	observeRawChatReceipt(c, respBody, false)
	gemini := newGeminiChatDelivery(originalModel, upstreamModel)
	gemini.observe(respBody)
	if gemini.empty() {
		return result, gemini.reject(c, account, requestID, &usage)
	}
	responseModel := gjson.GetBytes(respBody, "model").String()
	if requiresBillableGrokChatUsage(account, billingModel, upstreamModel, responseModel) && !hasBillableGrokChatUsage(usage) {
		upstreamRequestID := firstNonEmpty(requestID, resp.Header.Get("xai-request-id"))
		return nil, newGrokMissingUsageFailoverError(c, account, upstreamRequestID)
	}
	respBody = injectKimiCacheWriteUsage(c, respBody)
	respBody = applyRawChatCompletionsReasoningCompatResponse(account, upstreamModel, respBody)
	respBody = s.replaceModelInResponseBody(respBody, upstreamModel, originalModel)

	if s.responseHeaderFilter != nil {
		responseheaders.WriteFilteredHeaders(c.Writer.Header(), resp.Header, s.responseHeaderFilter)
	}
	writeChatReceiptAck(c)
	if ct := resp.Header.Get("Content-Type"); ct != "" {
		c.Writer.Header().Set("Content-Type", ct)
	} else {
		c.Writer.Header().Set("Content-Type", "application/json")
	}
	c.Writer.WriteHeader(http.StatusOK)
	_, _ = c.Writer.Write(respBody)

	return result, nil
}

// buildOpenAIChatCompletionsURL 拼接上游 Chat Completions 端点 URL。
//
//   - base 已是 /chat/completions：原样返回
//   - base 以 /v1 结尾：追加 /chat/completions
//   - base 以其他版本段结尾（如 /v4）：追加 /chat/completions
//   - 其他情况：追加 /v1/chat/completions
//
// 与 buildOpenAIResponsesURL 是姐妹函数。
func buildOpenAIChatCompletionsURL(base string) string {
	return buildOpenAIEndpointURL(base, "/v1/chat/completions")
}
