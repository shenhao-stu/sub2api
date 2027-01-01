package service

import (
	"context"
	"strings"
	"time"
)

// ModelAvailabilityDiagnosis describes whether the requested model can be
// served by any persistently eligible account in the group (active with its
// schedulable setting enabled), ignoring transient state such as rate limits,
// overload, temporary unschedulability, and runtime blocks. Handlers use this
// on the "no available accounts" error path to distinguish 404
// model_not_found from 503 service_unavailable.
type ModelAvailabilityDiagnosis struct {
	// HasAccountsInPool is true if the group has at least one persistently
	// eligible account on the queried platform (or, for Anthropic/Gemini, on
	// the platform plus mixed-scheduled Antigravity accounts).
	HasAccountsInPool bool
	// HasModelSupport is true if at least one account's model mapping admits
	// the requested model.
	HasModelSupport bool
	// HasRetiredSubscriptionModel records a ChatGPT upstream blocked by model
	// retirement, so an unsupported request can include migration guidance.
	HasRetiredSubscriptionModel bool
	// RetryAfterSeconds is positive only when every model-capable candidate has a known active rate limit for this request.
	RetryAfterSeconds int
	// CooldownHintSeconds is a bounded client hint. Internal quota waits use the actual reset.
	CooldownHintSeconds int
	// HasPausedRoute means an explicit route supports this model for this caller, but is paused.
	HasPausedRoute bool
}

// ModelAvailabilityDiagnoser is implemented by gateway services that can
// report whether the requested model is configured to be served by any
// account. Both *GatewayService and *OpenAIGatewayService implement this so
// handlers in either package can share a single classifier.
type ModelAvailabilityDiagnoser interface {
	DiagnoseModelAvailabilityForPlatform(
		ctx context.Context,
		groupID *int64,
		requestedModel string,
		platform string,
	) ModelAvailabilityDiagnosis
}

// DiagnoseModelAvailabilityForPlatform inspects accounts enabled for scheduling
// by persistent configuration and returns whether the requested model is
// configured to be served by any of them. The dedicated repository query
// bypasses scheduler snapshots and deliberately ignores transient rate-limit,
// overload, temporary-unschedulable, expiry, quota, and runtime-block state when
// deciding persistent eligibility; those transient cooldowns are instead
// reported as the earliest recovery time callers can turn into Retry-After.
//
// Safe to call on the error path: returns {true,true} on any internal failure
// or when the inputs preclude meaningful diagnosis (empty model, etc.), so
// callers stay on the 503 fallback branch.
func (s *GatewayService) DiagnoseModelAvailabilityForPlatform(
	ctx context.Context,
	groupID *int64,
	requestedModel string,
	platform string,
) ModelAvailabilityDiagnosis {
	return s.DiagnoseModelAvailabilityExcluding(ctx, groupID, requestedModel, platform, nil)
}

// DiagnoseModelAvailabilityExcluding uses the same visibility and model rules as
// normal diagnosis, omitting accounts that rejected this particular request.
func (s *GatewayService) DiagnoseModelAvailabilityExcluding(ctx context.Context, groupID *int64, requestedModel, platform string, excluded map[int64]struct{}) ModelAvailabilityDiagnosis {
	if s == nil {
		return ModelAvailabilityDiagnosis{HasAccountsInPool: true, HasModelSupport: true}
	}
	requestedModel = strings.TrimSpace(requestedModel)
	if requestedModel == "" {
		// No model specified — cannot decide model_not_found. Caller falls back to 503.
		return ModelAvailabilityDiagnosis{HasAccountsInPool: true, HasModelSupport: true}
	}
	poolActive := GenericCompositePoolActive(ctx)
	if !poolActive && strings.TrimSpace(platform) == "" {
		// Without a platform we cannot scope the lookup; bail out to the
		// 503 branch rather than make an unscoped scan.
		return ModelAvailabilityDiagnosis{HasAccountsInPool: true, HasModelSupport: true}
	}

	if s.accountRepo == nil {
		return ModelAvailabilityDiagnosis{HasAccountsInPool: true, HasModelSupport: true}
	}

	useMixed := false
	var platforms []string
	cachePlatform := platform
	if poolActive {
		platforms = activeCompositePoolPlatformsForDiagnosis(ctx)
		if len(platforms) == 0 {
			return ModelAvailabilityDiagnosis{HasAccountsInPool: true, HasModelSupport: true}
		}
		cachePlatform = "pool:" + strings.Join(platforms, ",")
	} else {
		useMixed = platform == PlatformAnthropic || platform == PlatformGemini
		platforms = []string{platform}
		if useMixed {
			platforms = append(platforms, PlatformAntigravity)
		}
	}

	queryGroupID := groupID
	includeGrouped := false
	if useMixed {
		// Preserve the generic scheduler's scope rules: an explicit group wins
		// for mixed scheduling, while group-less simple mode scans all accounts.
		if groupID == nil && s.cfg.UsesSharedSimpleModePool() {
			includeGrouped = true
		}
	} else if s.cfg.UsesSharedSimpleModePool() {
		queryGroupID = nil
		includeGrouped = true
	}

	key := modelAvailabilityDiagnosisCacheKey{
		platform:   cachePlatform,
		model:      requestedModel,
		noGroup:    queryGroupID == nil,
		grouped:    includeGrouped,
		contextKey: modelAvailabilityDiagnosisContextKey(ctx),
	}
	if queryGroupID != nil {
		key.groupID = *queryGroupID
	}
	loadDiag := func() (ModelAvailabilityDiagnosis, bool) {
		accounts, err := s.accountRepo.ListModelAvailabilityCandidates(ctx, queryGroupID, platforms, includeGrouped)
		if err != nil {
			return ModelAvailabilityDiagnosis{HasAccountsInPool: true, HasModelSupport: true}, false
		}
		accounts = filterAccountsByAffinityVisibility(ctx, accounts)
		diag := ModelAvailabilityDiagnosis{}
		var supported []*Account
		for i := range accounts {
			if _, skip := excluded[accounts[i].ID]; skip {
				continue
			}
			if useMixed && accounts[i].Platform == PlatformAntigravity && !accounts[i].IsMixedSchedulingEnabled() {
				continue
			}
			if poolActive && !genericCompositePoolAccountServable(&accounts[i]) {
				continue
			}
			diag.HasAccountsInPool = true
			isSup := false
			if poolActive {
				isSup = s.gatewaySchedulingModelSupported(ctx, &accounts[i], requestedModel)
			} else {
				isSup = s.isModelSupportedByAccountWithContext(ctx, &accounts[i], requestedModel)
			}
			if isSup {
				diag.HasModelSupport = true
				supported = append(supported, &accounts[i])
			}
		}
		if !diag.HasModelSupport && platform == PlatformAnthropic && groupID != nil {
			paused, err := s.hasPausedModelRoute(ctx, *groupID, requestedModel, excluded)
			if err != nil {
				return ModelAvailabilityDiagnosis{HasAccountsInPool: true, HasModelSupport: true}, false
			}
			diag.HasPausedRoute = paused
		}
		diag.RetryAfterSeconds = modelPoolRetryAfter(ctx, supported, requestedModel, time.Now())
		diag.CooldownHintSeconds = poolCooldownHint(ctx, supported, requestedModel, DownstreamRetryAfterMaxSeconds(s.cfg))
		cacheable := diag.HasAccountsInPool && diag.RetryAfterSeconds == 0 && diag.CooldownHintSeconds == 0
		return diag, cacheable
	}
	if excluded != nil {
		diag, _ := loadDiag()
		return diag
	}
	return s.modelAvailabilityDiagCache.getOrLoadSnapshot(key, func() (modelAvailabilityDiagnosisSnapshot, bool) {
		diag, cacheable := loadDiag()
		return modelAvailabilityDiagnosisSnapshot{diagnosis: diag}, cacheable
	}).diagnosis
}

// Consult explicit routes only on a selection failure. Paused accounts never
// re-enter the scheduler, and routes reserved for another tenant stay invisible.
func (s *GatewayService) hasPausedModelRoute(ctx context.Context, groupID int64, model string, excluded map[int64]struct{}) (bool, error) {
	group := s.groupFromContext(ctx, groupID)
	if group == nil && s.groupRepo != nil {
		var err error
		group, err = s.resolveGroupByID(ctx, groupID)
		if err != nil {
			return false, err
		}
	}
	if group == nil || !modelRoutingAppliesToPlatform(PlatformAnthropic, group.Platform) {
		return false, nil
	}
	ids := group.GetRoutingAccountIDs(model)
	if len(ids) == 0 {
		return false, nil
	}
	accounts, err := s.accountRepo.GetByIDs(ctx, ids)
	if err != nil {
		return false, err
	}
	tags := AccountAffinityTagsFromContext(ctx)
	for _, account := range accounts {
		if account == nil || account.Schedulable || account.Status != StatusActive || account.Platform != PlatformAnthropic {
			continue
		}
		if _, skip := excluded[account.ID]; skip || !s.isAccountInGroup(account, &groupID) || !isAccountVisibleForAffinity(tags, account) {
			continue
		}
		if s.isModelSupportedByAccountWithContext(ctx, account, model) {
			return true, nil
		}
	}
	return false, nil
}
