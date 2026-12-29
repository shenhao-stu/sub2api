package service

import "context"

// claimStickySession points a session at accountID for a request that may still
// have to undo it. It takes a missing key and one that holds a replaceable
// account: the account this request read at its start, or one it gave up on.
// Any other value was written by a parallel request of the same conversation
// and stays. The result reports whether this call wrote the binding: a key that
// already holds accountID is someone else's and must not be rolled back.
func (s *GatewayService) claimStickySession(ctx context.Context, groupID *int64, sessionHash string, accountID int64, replaceable []int64) (bool, error) {
	if sessionHash == "" || accountID <= 0 || s.cache == nil {
		return false, nil
	}
	cache, ok := s.cache.(GatewayStickySessionCompareCache)
	if !ok {
		err := s.BindStickySession(ctx, groupID, sessionHash, accountID)
		return err == nil, err
	}
	if current, err := s.cache.GetSessionAccountID(ctx, derefGroupID(groupID), sessionHash); err == nil && current == accountID {
		return false, nil
	}
	return cache.CompareAndBindSessionAccountID(ctx, derefGroupID(groupID), sessionHash, accountID, replaceable, stickySessionTTL)
}

// bindSelectedAccount records the account a selection acquired a slot on, before
// the request is sent. See claimStickySession for what a relay account may take.
func (s *GatewayService) bindSelectedAccount(ctx context.Context, groupID *int64, sessionHash string, selection *AccountSelectionResult) {
	if selection.Account.ownSessionsOnly() {
		return // see BindStickySessionAfterWait
	}
	if !gatewayProfitControlGateActive(ctx) && selection.Account.IsAnthropicAPIKeyPassthroughEnabled() {
		if wrote, err := s.claimStickySession(ctx, groupID, sessionHash, selection.Account.ID, selection.stickyReplaceable); err == nil && wrote {
			markStickySelectionBound(ctx)
		}
	} else {
		_ = s.bindGatewayStickySessionDuringSelection(ctx, groupID, sessionHash, selection.Account.ID)
	}
	if tracker := stickySelectionTrackerFromContext(ctx); tracker != nil && tracker.bound {
		selection.stickySessionBound = true
	}
}

// BindStickySessionAfterWait records the account of a request that queued for a
// slot. The conversation may have moved while it waited: on a native relay each
// move rewrites the whole prompt cache, so a waiter does not pull it back. Other
// accounts, and requests under a profit gate, keep their existing write.
func (s *GatewayService) BindStickySessionAfterWait(ctx context.Context, groupID *int64, sessionHash string, selection *AccountSelectionResult) (bool, error) {
	if selection == nil || selection.Account == nil {
		return false, nil
	}
	account := selection.Account
	if account.ownSessionsOnly() {
		return false, nil // the record of the conversation leads back here; the binding is for the others
	}
	if gatewayProfitControlGateActive(ctx) || !account.IsAnthropicAPIKeyPassthroughEnabled() {
		return s.BindStickySessionAfterProfitAdmissionStatus(ctx, groupID, sessionHash, account.ID)
	}
	return s.claimStickySession(ctx, groupID, sessionHash, account.ID, selection.stickyReplaceable)
}

// replaceableAccounts lists the bindings this selection may overwrite: the one
// the request read, one it found to have moved without being able to follow, and
// the accounts the request gave up on.
func (t *stickySelectionTracker) replaceableAccounts() []int64 {
	out := make([]int64, 0, len(t.excluded)+2)
	for _, id := range []int64{t.initialAccountID, t.movedAccountID} {
		if id > 0 {
			out = append(out, id)
		}
	}
	for id := range t.excluded {
		out = append(out, id)
	}
	return out
}

// clearStickySession drops the binding of an account that can no longer serve
// the session. A relay account's binding is dropped only while it still names
// that account: the value read at the start of the request can be old, and a
// parallel request may have moved the conversation already.
func (s *GatewayService) clearStickySession(ctx context.Context, groupID *int64, sessionHash string, account *Account) {
	if s.isRelayCandidate(ctx, account) {
		_ = s.RollbackTentativeStickySession(ctx, groupID, sessionHash, account.ID, 0)
	} else {
		_ = s.cache.DeleteSessionAccountID(ctx, derefGroupID(groupID), sessionHash)
	}
	markStickySelectionCleared(ctx)
}

// movedStickyAccount returns the relay account a parallel request moved the
// session to since this request read its binding, if it can take this request.
// Following it keeps one conversation, and one prompt cache, on one account.
func (s *GatewayService) movedStickyAccount(ctx context.Context, groupID *int64, sessionHash string, readAccountID int64, candidates []*Account) *Account {
	if sessionHash == "" || readAccountID <= 0 || s.cache == nil {
		return nil
	}
	current, err := s.cache.GetSessionAccountID(ctx, derefGroupID(groupID), sessionHash)
	if err != nil || current <= 0 || current == readAccountID {
		return nil
	}
	if tracker := stickySelectionTrackerFromContext(ctx); tracker != nil {
		tracker.movedAccountID = current
	}
	for _, account := range candidates {
		if account.ID == current && s.isRelayCandidate(ctx, account) {
			return account
		}
	}
	return nil
}

// isRelayCandidate reports whether a scheduling candidate is an Anthropic
// passthrough account. The scheduler's snapshot does not carry that flag, so it
// is read from the full account.
func (s *GatewayService) isRelayCandidate(ctx context.Context, account *Account) bool {
	if account == nil || account.Platform != PlatformAnthropic || account.Type != AccountTypeAPIKey {
		return false
	}
	if snapshot := s.selectionSnapshot(ctx); snapshot != nil {
		full, err := snapshot.GetAccount(ctx, account.ID)
		return err == nil && full.IsAnthropicAPIKeyPassthroughEnabled()
	}
	return account.IsAnthropicAPIKeyPassthroughEnabled()
}
