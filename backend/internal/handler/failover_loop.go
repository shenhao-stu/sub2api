package handler

import (
	"context"
	"net/http"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/Wei-Shaw/sub2api/internal/pkg/logger"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"go.uber.org/zap"
)

// TempUnscheduler 用于 HandleFailoverError 中同账号重试耗尽后的临时封禁。
// GatewayService 隐式实现此接口。
type TempUnscheduler interface {
	TempUnscheduleRetryableError(ctx context.Context, accountID int64, failoverErr *service.UpstreamFailoverError)
}

// FailoverAction 表示 failover 错误处理后的下一步动作
type FailoverAction int

const (
	// FailoverContinue 继续循环（同账号重试或切换账号，调用方统一 continue）
	FailoverContinue FailoverAction = iota
	// FailoverExhausted 切换次数耗尽（调用方应返回错误响应）
	FailoverExhausted
	// FailoverCanceled context 已取消（调用方应直接 return）
	FailoverCanceled
)

const (
	// maxSameAccountRetries 同账号重试次数默认上限（针对 RetryableOnSameAccount 错误）。
	// 生产调用方通常传入账号级配置 account.GetPoolModeRetryCount()，该常量仅作兜底/测试默认值。
	maxSameAccountRetries = 3
	// sameAccountRetryDelay 同账号重试间隔
	sameAccountRetryDelay = 500 * time.Millisecond
	// maxRequestScopedRetryDelay 限制请求级瞬时错误的指数退避上限，避免高重试配置
	// 将单次请求拖入分钟级等待。
	maxRequestScopedRetryDelay = 8 * time.Second
	// singleAccountBackoffDelay 单账号分组 503 退避重试固定延时。
	// Service 层在 SingleAccountRetry 模式下已做充分原地重试（最多 3 次、总等待 30s），
	// Handler 层只需短暂间隔后重新进入 Service 层即可。
	singleAccountBackoffDelay = 2 * time.Second
	// maxProfitVetoAttempts 单次请求内允许的分组利润门终检否决次数上限。
	// 利润否决不产生上游请求，因此不会推进 SwitchCount；没有独立上限的话，
	// 「选号 → 终检否决 → 重选」在候选池与账号快照短暂不一致时可以空转很久。
	// 取值与 maxAccountSwitches 默认值一致：混合定价的大分组仍有充分重选机会，
	// 同时把整池越线时的无谓选号开销限制在常数级。
	maxProfitVetoAttempts = 10
)

// profitVetoExhaustedMessage 是利润否决次数耗尽时返回给客户端的文案。
// 语义上等同于「无可用账号」：候选账号都不满足分组的利润约束。
const profitVetoExhaustedMessage = "No available accounts: all candidates rejected by group profit control"

func appendUpstreamRetryAfterField(fields []zap.Field, failoverErr *service.UpstreamFailoverError) []zap.Field {
	if failoverErr != nil && failoverErr.UpstreamRetryAfter > 0 {
		return append(fields, zap.Duration("upstream_retry_after", failoverErr.UpstreamRetryAfter))
	}
	return fields
}

func sameAccountRetryDelayFor(failoverErr *service.UpstreamFailoverError, retryCount int) time.Duration {
	if failoverErr == nil {
		return sameAccountRetryDelay
	}
	if failoverErr.SameAccountRetryDelay > 0 {
		return failoverErr.SameAccountRetryDelay
	}
	if !failoverErr.RequestScopedTransient || retryCount <= 1 {
		return sameAccountRetryDelay
	}

	delay := sameAccountRetryDelay
	for i := 1; i < retryCount; i++ {
		if delay >= maxRequestScopedRetryDelay/2 {
			return maxRequestScopedRetryDelay
		}
		delay *= 2
	}
	return delay
}

// wsSameAccountRetryAllowed preserves the WebSocket retry contract: an OAuth
// 429 deadline or a request-scoped transient failure may use the existing
// retry budget. The caller checks that the current turn can be replayed.
func wsSameAccountRetryAllowed(account *service.Account, failoverErr *service.UpstreamFailoverError, retryCount int) bool {
	if account == nil || failoverErr == nil {
		return false
	}
	if (failoverErr.StatusCode != http.StatusTooManyRequests || failoverErr.SameAccountRetryDeadline.IsZero()) && !failoverErr.RequestScopedTransient {
		return false
	}
	return sameAccountRetryAllowed(failoverErr, retryCount, effectiveSameAccountRetryLimit(failoverErr, account))
}

func sameAccountRetryAllowed(failoverErr *service.UpstreamFailoverError, retryCount, retryLimit int) bool {
	if failoverErr == nil || failoverErr.ExcludeFromRetry || !failoverErr.RetryableOnSameAccount {
		return false
	}
	if !sameAccountRetryDeadlineAllows(failoverErr) {
		return false
	}
	// Error-specific caps (Grok capacity/stream-idle) remain hard limits even
	// when the error also carries a freshly reconstructed deadline.
	if failoverErr.SameAccountRetryMax > 0 {
		if retryLimit <= 0 {
			return false
		}
		if failoverErr.SameAccountRetryMax < retryLimit {
			retryLimit = failoverErr.SameAccountRetryMax
		}
		return retryCount < retryLimit
	}
	// OAuth 429 explicitly opts into a deadline window. It is intentionally not
	// bounded by the ordinary/default pool retry count.
	if !failoverErr.SameAccountRetryDeadline.IsZero() {
		return true
	}
	return retryLimit > 0 && retryCount < retryLimit
}

// sameAccountRetryDeadlineAllows prevents a retry from starting after the
// service-provided same-account retry window has elapsed.
func sameAccountRetryDeadlineAllows(failoverErr *service.UpstreamFailoverError) bool {
	return failoverErr == nil || failoverErr.SameAccountRetryDeadline.IsZero() || time.Now().Before(failoverErr.SameAccountRetryDeadline)
}

// sameAccountRetryDeadlineBound reports whether the same-account retry budget is
// bounded by the OAuth 429 deadline window rather than the pool-mode retry
// count. sameAccountRetryAllowed ignores the count in that case on purpose: the
// window, not a counter, decides how many attempts fit.
//
// Like sameAccountRetryLogLimit it describes the budget shape only: it is meant
// to be called once sameAccountRetryAllowed has accepted the attempt, so it does
// not re-check RetryableOnSameAccount or an already elapsed deadline.
func sameAccountRetryDeadlineBound(failoverErr *service.UpstreamFailoverError) bool {
	return failoverErr != nil &&
		failoverErr.SameAccountRetryMax <= 0 &&
		!failoverErr.SameAccountRetryDeadline.IsZero()
}

// sameAccountRetryLogLimit reports the retry cap that actually applies, so the
// structured retry logs never print a retry_count above the retry_limit they
// report (see #9245). A deadline-bound budget has no count cap: it is logged as
// -1 (0 already means same-account retries are disabled) and the remaining
// window is carried by sameAccountRetryBudgetRemaining.
func sameAccountRetryLogLimit(failoverErr *service.UpstreamFailoverError, retryLimit int) int {
	if sameAccountRetryDeadlineBound(failoverErr) {
		return -1
	}
	if failoverErr == nil || failoverErr.SameAccountRetryMax <= 0 {
		return retryLimit
	}
	if retryLimit <= 0 {
		return retryLimit
	}
	if failoverErr.SameAccountRetryMax < retryLimit {
		return failoverErr.SameAccountRetryMax
	}
	return retryLimit
}

// sameAccountRetryBudgetRemaining reports how much of the deadline-bound
// same-account retry budget is left. It is zero for count-bound budgets and for
// windows that already elapsed, matching sameAccountRetryDeadlineAllows.
//
// The log field is emitted unconditionally so the event schema stays fixed for
// log pipelines; read 0 together with retry_limit=-1 as "window already spent"
// and with a positive retry_limit as "count-bound budget".
func sameAccountRetryBudgetRemaining(failoverErr *service.UpstreamFailoverError) time.Duration {
	if !sameAccountRetryDeadlineBound(failoverErr) {
		return 0
	}
	remaining := time.Until(failoverErr.SameAccountRetryDeadline)
	if remaining <= 0 {
		return 0
	}
	return remaining
}

// effectiveSameAccountRetryLimit applies an error-specific cap without
// overriding an explicit account setting of zero (which disables retries).
func effectiveSameAccountRetryLimit(failoverErr *service.UpstreamFailoverError, account *service.Account) int {
	if account == nil {
		return 0
	}
	limit := account.GetPoolModeRetryCount()
	if limit > 0 && failoverErr != nil && failoverErr.SameAccountRetryMax > 0 && failoverErr.SameAccountRetryMax < limit {
		return failoverErr.SameAccountRetryMax
	}
	return limit
}

// FailoverState 跨循环迭代共享的 failover 状态
type FailoverState struct {
	SwitchCount           int
	MaxSwitches           int
	FailedAccountIDs      map[int64]struct{}
	SameAccountRetryCount map[int64]int
	LastFailoverErr       *service.UpstreamFailoverError
	ForceCacheBilling     bool
	hasBoundSession       bool
	// boundAccountID 是请求开始时粘性会话绑定的账号（无绑定为 0），
	// 供 ForceCacheBillingFor 判断最终服务账号是否就是原绑定账号。
	boundAccountID int64

	// Native policy and profit exclusions remain ineligible for this request.
	nonRetryableAccountIDs map[int64]struct{}
	agyWorkerFailures      map[int64]struct{}
	agyQueueSpentMS        map[int64]int
	selectionRetryPending  bool
	// seatRefusals holds the moves after a native relay proved that this request
	// did not run there: one per reason, outside SwitchCount and MaxSwitches.
	seatRefusals map[service.GatewayFailureReason]struct{}
	// seatRefusal is the first such answer, while it still describes the request.
	seatRefusal           *service.UpstreamFailoverError
	verifiedQuotaFallback bool
	// profitVetoCount 本次请求累计的利润否决次数，用于 maxProfitVetoAttempts 上限。
	profitVetoCount int
}

// NewFailoverState 创建 failover 状态
func NewFailoverState(maxSwitches int, hasBoundSession bool) *FailoverState {
	return &FailoverState{
		MaxSwitches:            maxSwitches,
		FailedAccountIDs:       make(map[int64]struct{}),
		SameAccountRetryCount:  make(map[int64]int),
		hasBoundSession:        hasBoundSession,
		nonRetryableAccountIDs: make(map[int64]struct{}),
	}
}

// isInitialSelection distinguishes an empty initial pool from a failed upstream
// attempt followed by reselection. Same-account retries leave exclusions empty.
func (s *FailoverState) isInitialSelection() bool {
	return len(s.FailedAccountIDs) == 0 && s.LastFailoverErr == nil
}

// SetBoundAccountID 记录请求开始时粘性会话绑定的账号 ID。
// 仅在 hasBoundSession 为 true 时生效；调用方传入的 ID 必须在 failover
// 循环改写本地绑定变量之前取得。
func (s *FailoverState) SetBoundAccountID(accountID int64) {
	if s.hasBoundSession && accountID > 0 {
		s.boundAccountID = accountID
	}
}

// bindConversation takes the place of the session's binding for a conversation
// that went to its dedicated account: only that account can hold its cache, and
// a new conversation has none anywhere.
func (s *FailoverState) bindConversation(accountID int64, started bool) {
	s.hasBoundSession, s.boundAccountID = started, 0
	s.SetBoundAccountID(accountID)
}

// ForceCacheBillingFor 返回由 accountID 完成本次请求时是否强制缓存计费。
// failover 后最终回到粘性会话原绑定账号时，该账号的上游 usage 已如实反映
// 缓存命中，不再把 input_tokens 转为 cache_read 计费；其余情况沿用
// ForceCacheBilling。
func (s *FailoverState) ForceCacheBillingFor(accountID int64) bool {
	if !s.ForceCacheBilling {
		return false
	}
	return s.boundAccountID == 0 || accountID != s.boundAccountID
}

// forceCacheForMessages keeps the live SSE meter, the wire_final receipt and
// the debit on the same input buckets. A trusted relay settles passthrough
// streams from the provider frames, which do not include a switch discount.
// Only the authenticated affinity middleware can establish this context.
// Other clients and buffered responses retain their existing policy.
func (s *FailoverState) forceCacheForMessages(ctx context.Context, account *service.Account, stream bool) bool {
	if !s.ForceCacheBillingFor(account.ID) {
		return false
	}
	return !(stream && account.IsAnthropicAPIKeyPassthroughEnabled() &&
		len(service.AccountAffinityTagsFromContext(ctx)) == 1)
}

// RecordProfitVeto 记录一次分组利润门终检否决：把账号加入排除列表（同时登记到
// 利润否决集，使其不被 503 退避分支清掉）并递增否决计数。
//
// 返回 FailoverContinue 表示调用方可以继续重选下一个账号；返回 FailoverExhausted
// 表示本次请求的利润否决次数已达上限，调用方应按「无可用账号」终止，
// 不得继续 continue。
func (s *FailoverState) RecordProfitVeto(accountID int64) FailoverAction {
	s.FailedAccountIDs[accountID] = struct{}{}
	if s.nonRetryableAccountIDs == nil {
		s.nonRetryableAccountIDs = make(map[int64]struct{})
	}
	s.nonRetryableAccountIDs[accountID] = struct{}{}
	s.profitVetoCount++
	if s.profitVetoCount >= maxProfitVetoAttempts {
		return FailoverExhausted
	}
	return FailoverContinue
}

// ProfitVetoCount 返回本次请求累计的利润否决次数（供日志使用）。
func (s *FailoverState) ProfitVetoCount() int { return s.profitVetoCount }

// allExclusionsAreNonRetryable prevents retrying an unchanged policy-blocked pool.
func (s *FailoverState) allExclusionsAreNonRetryable() bool {
	if len(s.nonRetryableAccountIDs) == 0 || len(s.FailedAccountIDs) == 0 {
		return false
	}
	for id := range s.FailedAccountIDs {
		if _, ok := s.nonRetryableAccountIDs[id]; !ok {
			return false
		}
	}
	return true
}

// limitAGYRequeue keeps the same peer out of the selection-backoff loop
// when another full queue window no longer fits. Only a queue refusal can
// advance the counter. No request is canceled and no retry is added.
func (s *FailoverState) limitAGYRequeue(account *service.Account, failure *service.UpstreamFailoverError) {
	if failure.RespectAGYQuota(account) {
		return
	}
	wait, limit, budget, ok := failure.AGYQueueWait(account)
	if !ok {
		return
	}
	if s.agyQueueSpentMS == nil {
		s.agyQueueSpentMS = make(map[int64]int)
	}
	// Clamp scheduler jitter to the advertised window. Never spend an
	// additional window just because a timer woke a few milliseconds late.
	s.agyQueueSpentMS[account.ID] += min(wait, limit)
	if s.agyQueueSpentMS[account.ID]+limit > budget {
		failure.ExcludeFromRetry = true
	}
}

func (s *FailoverState) handleMessagesFailover(ctx context.Context, unscheduler TempUnscheduler, account *service.Account, failure *service.UpstreamFailoverError) FailoverAction {
	if account.Platform == service.PlatformAnthropic && account.Type == service.AccountTypeAPIKey && (failure.NativePolicyNotReady() || failure.PoolUnavailable()) {
		// The peer refused admission or could not confirm its policy. Keep its exclusion
		// through selection backoff without changing its eligibility for future requests.
		failure.ExcludeFromRetry = true
	}
	// A cold AGY worker can spend two minutes starting its CLI. Allow one
	// recovery attempt per relay, without blacklisting it for the next user.
	if account.IsAnthropicAPIKeyPassthroughEnabled() && failure.AGYWorkerUnavailable() {
		if s.agyWorkerFailures == nil {
			s.agyWorkerFailures = make(map[int64]struct{})
		}
		if _, seen := s.agyWorkerFailures[account.ID]; seen {
			failure.ExcludeFromRetry = true
		}
		s.agyWorkerFailures[account.ID] = struct{}{}
	}
	if isUndispatchedQuotaGuard(account.Platform, failure) {
		s.verifiedQuotaFallback = true
	} else if s.verifiedQuotaFallback && failure != nil && failure.StatusCode == http.StatusServiceUnavailable &&
		account.Platform == service.PlatformAnthropic && account.Type == service.AccountTypeAPIKey && account.IsPoolMode() &&
		!failure.RetryableOnSameAccount && !account.IsPoolModeRetryableStatus(http.StatusServiceUnavailable) {
		// Exhaustion backoff may discover a different peer. Keep this peer's
		// 503 exclusion for the request, as its pool policy forbids retrying it.
		s.nonRetryableAccountIDs[account.ID] = struct{}{}
	}
	return s.HandleFailoverError(ctx, unscheduler, account.ID, account.Platform, account.GetPoolModeRetryCount(), failure)
}

// HandleFailoverError 处理 UpstreamFailoverError，返回下一步动作。
// 包含：缓存计费判断、同账号重试、临时封禁、切换计数、Antigravity 延时。
func (s *FailoverState) HandleFailoverError(
	ctx context.Context,
	gatewayService TempUnscheduler,
	accountID int64,
	platform string,
	retryLimit int,
	failoverErr *service.UpstreamFailoverError,
) FailoverAction {
	// 客户端已断开：failover 只会用已取消的 context 重新选号并必然失败，
	// 不应再被当成账号耗尽处理（误报 502）。
	if ctx != nil && ctx.Err() != nil {
		return FailoverCanceled
	}
	s.selectionRetryPending = false
	s.LastFailoverErr = failoverErr
	if failoverErr == nil || !failoverErr.ShouldRetryNextAccount() {
		return FailoverExhausted
	}

	if failoverErr.ExcludeFromRetry {
		if s.nonRetryableAccountIDs == nil {
			s.nonRetryableAccountIDs = make(map[int64]struct{})
		}
		s.nonRetryableAccountIDs[accountID] = struct{}{}
	}

	// 同账号重试不算切换账号，粘性会话仅在实际切换时强制缓存计费。
	retryCount := s.SameAccountRetryCount[accountID]
	sameAccountRetry := sameAccountRetryAllowed(failoverErr, retryCount, retryLimit)
	if needForceCacheBilling(s.hasBoundSession, failoverErr, sameAccountRetry) {
		s.ForceCacheBilling = true
	}

	// 同账号重试：对 RetryableOnSameAccount 的临时性错误，先在同一账号上重试。
	// 重试次数上限 retryLimit 由调用方传入（账号级 pool_mode_retry_count 配置）。
	if sameAccountRetry {
		s.SameAccountRetryCount[accountID]++
		retryDelay := sameAccountRetryDelayFor(failoverErr, s.SameAccountRetryCount[accountID])
		retryFields := appendUpstreamRetryAfterField([]zap.Field{
			zap.Int64("account_id", accountID),
			zap.Int("upstream_status", failoverErr.StatusCode),
			zap.Int("same_account_retry_count", s.SameAccountRetryCount[accountID]),
			zap.Int("same_account_retry_max", sameAccountRetryLogLimit(failoverErr, retryLimit)),
			zap.Duration("retry_delay", retryDelay),
			zap.Duration("retry_budget_remaining", sameAccountRetryBudgetRemaining(failoverErr)),
		}, failoverErr)
		logger.FromContext(ctx).Warn("gateway.failover_same_account_retry", retryFields...)
		if !sleepWithContext(ctx, retryDelay) {
			return FailoverCanceled
		}
		return FailoverContinue
	}

	// 同账号重试用尽，执行临时封禁
	if failoverErr.RetryableOnSameAccount && !failoverErr.ExcludeFromRetry {
		gatewayService.TempUnscheduleRetryableError(ctx, accountID, failoverErr)
	}

	// 加入失败列表
	s.FailedAccountIDs[accountID] = struct{}{}

	if failoverErr.IsNativeSeatRefusal() {
		return s.moveAfterSeatRefusal(ctx, accountID, failoverErr)
	}
	if failoverErr.StatusCode != http.StatusTooManyRequests && failoverErr.StatusCode != http.StatusServiceUnavailable {
		// This attempt may have run: "nothing was done" is no longer true.
		s.seatRefusal = nil
	}

	// 检查是否耗尽
	if s.SwitchCount >= s.MaxSwitches {
		return FailoverExhausted
	}

	// 递增切换计数
	s.SwitchCount++
	switchFields := appendUpstreamRetryAfterField([]zap.Field{
		zap.Int64("account_id", accountID),
		zap.Int("upstream_status", failoverErr.StatusCode),
		zap.Int("switch_count", s.SwitchCount),
		zap.Int("max_switches", s.MaxSwitches),
	}, failoverErr)
	logger.FromContext(ctx).Warn("gateway.failover_switch_account", switchFields...)

	// Antigravity 平台换号线性递增延时
	if platform == service.PlatformAntigravity {
		delay := time.Duration(s.SwitchCount-1) * time.Second
		if !sleepWithContext(ctx, delay) {
			return FailoverCanceled
		}
	}

	return FailoverContinue
}

// moveAfterSeatRefusal lets a request leave one seat per reason. The
// second seat with the same answer ends it: the client reads that answer.
func (s *FailoverState) moveAfterSeatRefusal(ctx context.Context, accountID int64, failure *service.UpstreamFailoverError) FailoverAction {
	if s.seatRefusal == nil {
		s.seatRefusal = failure
	}
	if _, moved := s.seatRefusals[failure.Reason]; moved {
		return FailoverExhausted
	}
	if s.seatRefusals == nil {
		s.seatRefusals = make(map[service.GatewayFailureReason]struct{}, 1)
	}
	s.seatRefusals[failure.Reason] = struct{}{}
	logger.FromContext(ctx).Warn("gateway.failover_switch_account",
		zap.Int64("account_id", accountID),
		zap.Int("upstream_status", failure.StatusCode),
		zap.String("seat_refusal", string(failure.Reason)),
		zap.Int("switch_count", s.SwitchCount),
		zap.Int("max_switches", s.MaxSwitches),
	)
	return FailoverContinue
}

// exhaustedFailure is what the client reads when no account is left: the
// refusal, if every later account turned the request away as well.
func (s *FailoverState) exhaustedFailure() *service.UpstreamFailoverError {
	if s.seatRefusal != nil {
		return s.seatRefusal
	}
	return s.LastFailoverErr
}

// HandleSelectionExhausted 处理选号失败（所有候选账号都在排除列表中）时的退避重试决策。
// 针对 Antigravity 单账号分组的 503 (MODEL_CAPACITY_EXHAUSTED) 场景：
// 清除排除列表、等待退避后重新选号。
//
// 返回 FailoverContinue 时，调用方应设置 SingleAccountRetry context 并 continue。
// 返回 FailoverExhausted 时，调用方应返回错误响应。
// 返回 FailoverCanceled 时，调用方应直接 return。
func (s *FailoverState) HandleSelectionExhausted(ctx context.Context) FailoverAction {
	// 客户端已断开时选号失败是 context canceled 的必然结果，
	// 不代表账号耗尽，直接按取消终止。
	if ctx.Err() != nil {
		return FailoverCanceled
	}

	// A second empty selection without a new upstream attempt cannot advance
	// SwitchCount. Stop instead of spinning until the client disconnects.
	if s.selectionRetryPending {
		return FailoverExhausted
	}

	if s.LastFailoverErr != nil &&
		s.LastFailoverErr.StatusCode == http.StatusServiceUnavailable &&
		s.SwitchCount <= s.MaxSwitches {

		if s.allExclusionsAreNonRetryable() {
			logger.FromContext(ctx).Warn("gateway.failover_selection_exhausted_by_policy",
				zap.Int("profit_veto_count", s.profitVetoCount),
				zap.Int("excluded_accounts", len(s.FailedAccountIDs)),
			)
			return FailoverExhausted
		}

		logger.FromContext(ctx).Warn("gateway.failover_single_account_backoff",
			zap.Duration("backoff_delay", singleAccountBackoffDelay),
			zap.Int("switch_count", s.SwitchCount),
			zap.Int("max_switches", s.MaxSwitches),
		)
		if !sleepWithContext(ctx, singleAccountBackoffDelay) {
			return FailoverCanceled
		}
		logger.FromContext(ctx).Warn("gateway.failover_single_account_retry",
			zap.Int("switch_count", s.SwitchCount),
			zap.Int("max_switches", s.MaxSwitches),
		)
		s.selectionRetryPending = true
		s.FailedAccountIDs = make(map[int64]struct{})
		// Policy exclusions survive ordinary transient-error backoff.
		for id := range s.nonRetryableAccountIDs {
			s.FailedAccountIDs[id] = struct{}{}
		}
		return FailoverContinue
	}
	return FailoverExhausted
}

// needForceCacheBilling 判断 failover 时是否需要强制缓存计费。
// 粘性会话实际切换账号、或上游明确标记时，将 input_tokens 转为 cache_read 计费。
func needForceCacheBilling(hasBoundSession bool, failoverErr *service.UpstreamFailoverError, sameAccountRetry bool) bool {
	return (hasBoundSession && !sameAccountRetry) || (failoverErr != nil && failoverErr.ForceCacheBilling)
}

// failoverClientGone 判断下游客户端是否已断开（请求 context 已取消）。
// 客户端断开后 failover 必须静默终止：用已取消的 context 重新选号只会得到
// context.Canceled，并被误报成账号耗尽（通用 502）；上游 detach 的在途请求
// 照常完成计费，但不再为无人接收的响应启动新的上游尝试。
// 响应尚未提交时把状态码标记为 499（client closed request），供访问日志归类。
func failoverClientGone(c *gin.Context) bool {
	if c == nil || c.Request == nil || c.Request.Context().Err() == nil {
		return false
	}
	// 先停 compact 心跳（接管 ResponseWriter，建立 happens-before），与
	// handleStreamingAwareError/errorResponse 等终结路径对齐，避免心跳
	// goroutine 与下面的状态标记并发触碰同一 writer。心跳已提交 200 时
	// 状态码已固化，不再标 499。
	if service.StopOpenAICompactSSEKeepaliveCommitted(c) {
		return true
	}
	if !c.Writer.Written() {
		c.Status(statusClientClosedRequest)
	}
	return true
}

// sleepWithContext 等待指定时长，返回 false 表示 context 已取消。
func sleepWithContext(ctx context.Context, d time.Duration) bool {
	if d <= 0 {
		return true
	}
	select {
	case <-ctx.Done():
		return false
	case <-time.After(d):
		return true
	}
}
