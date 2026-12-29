//go:build unit

package service

import (
	"context"
	"slices"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// seatBindingCache mirrors the compare-and-bind and compare-and-rollback scripts.
type seatBindingCache struct {
	mockGatewayCacheForPlatform
	reads int
}

func (m *seatBindingCache) GetSessionAccountID(ctx context.Context, groupID int64, session string) (int64, error) {
	m.reads++
	if id, ok := m.sessionBindings[session]; ok {
		return id, nil
	}
	return 0, ErrStickySessionNotFound
}

func (m *seatBindingCache) CompareAndBindSessionAccountID(_ context.Context, _ int64, session string, account int64, replaceable []int64, _ time.Duration) (bool, error) {
	current := m.sessionBindings[session]
	if current != 0 && current != account && !slices.Contains(replaceable, current) {
		return false, nil
	}
	m.sessionBindings[session] = account
	return true, nil
}

func (m *seatBindingCache) CompareAndRollbackSessionAccountID(_ context.Context, _ int64, session string, expected, restore int64, _ time.Duration) (bool, error) {
	if m.sessionBindings[session] != expected {
		return false, nil
	}
	if restore == 0 {
		delete(m.sessionBindings, session)
	} else {
		m.sessionBindings[session] = restore
	}
	return true, nil
}

func newSeatBindingCache(bound int64) *seatBindingCache {
	c := &seatBindingCache{}
	c.sessionBindings = map[string]int64{}
	if bound > 0 {
		c.sessionBindings["s"] = bound
	}
	return c
}

func TestBindStickySessionAfterWait(t *testing.T) {
	const home, peer, sibling = int64(1), int64(2), int64(3)
	for _, tc := range []struct {
		name                             string
		current, account, initial, wants int64
		failed                           map[int64]struct{}
		passthrough, wrote               bool
	}{
		{"home, moved by another request", sibling, home, home, sibling, nil, true, false},
		{"home, still bound", home, home, home, home, nil, true, false},
		{"home, binding expired", 0, home, home, home, nil, true, true},
		{"queued on a peer because home is unusable", home, peer, home, peer, nil, true, true},
		{"queued on a peer after a failed account", sibling, peer, home, peer, map[int64]struct{}{sibling: {}}, true, true},
		{"queued on a peer, moved by another request", sibling, peer, home, sibling, nil, true, false},
		{"another account type writes as before", sibling, home, home, home, nil, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cache := newSeatBindingCache(tc.current)
			s := &GatewayService{cache: cache}
			account := &Account{ID: tc.account, Platform: PlatformAnthropic, Type: AccountTypeAPIKey, Extra: map[string]any{"anthropic_passthrough": tc.passthrough}}
			wrote, err := s.BindStickySessionAfterWait(context.Background(), nil, "s", &AccountSelectionResult{Account: account, stickyReplaceable: (&stickySelectionTracker{initialAccountID: tc.initial, excluded: tc.failed}).replaceableAccounts()})
			require.NoError(t, err)
			require.Equal(t, tc.wrote, wrote)
			require.Equal(t, tc.wants, cache.sessionBindings["s"])
		})
	}
}

// seatSchedule is three relay accounts by priority; "s" is bound to account 1.
func seatSchedule(t *testing.T, bound int64) (*affinityScheduleFixture, *seatBindingCache) {
	t.Helper()
	f := newAffinityScheduleFixture(nil)
	base := f.repo.accounts[1]
	f.repo.accounts = nil
	for id := int64(1); id <= 3; id++ {
		a := base
		a.ID, a.Priority, a.Concurrency = id, int(id), 10
		a.Extra = map[string]any{"anthropic_passthrough": true}
		f.repo.accounts = append(f.repo.accounts, a)
	}
	f.repo.accountsByID = map[int64]*Account{}
	for i := range f.repo.accounts {
		f.repo.accountsByID[f.repo.accounts[i].ID] = &f.repo.accounts[i]
	}
	f.svc.cfg.Gateway.Scheduling.StickySessionMaxWaiting = 3
	f.svc.cfg.Gateway.Scheduling.StickySessionWaitTimeout = 45 * time.Second
	cache := newSeatBindingCache(bound)
	f.svc.cache = cache
	return f, cache
}

func TestSelectionFollowsAConversationThatMoved(t *testing.T) {
	for _, tc := range []struct {
		name                string
		current             int64 // the binding when selection runs; the request read 1 at its start
		homePaused          bool
		excluded            map[int64]struct{}
		busy                map[int64]bool // no free slot
		waiting             map[int64]int
		otherType           bool // account 3 is not a relay account
		wants, wantsBinding int64
		wantsWait           bool
	}{
		{name: "home healthy", current: 3, wants: 1, wantsBinding: 3},
		{name: "home failed, moved to 3", current: 3, excluded: map[int64]struct{}{1: {}}, wants: 3, wantsBinding: 3},
		{name: "home failed, not moved", current: 1, excluded: map[int64]struct{}{1: {}}, wants: 2, wantsBinding: 2},
		{name: "home paused, moved to 3", current: 3, homePaused: true, wants: 3, wantsBinding: 3},
		{name: "home full, moved to 3", current: 3, busy: map[int64]bool{1: true}, waiting: map[int64]int{1: 3}, wants: 3, wantsBinding: 3},
		{name: "home failed, 3 is busy", current: 3, excluded: map[int64]struct{}{1: {}}, busy: map[int64]bool{3: true}, wants: 3, wantsBinding: 3, wantsWait: true},
		{name: "home failed, 3 is full", current: 3, excluded: map[int64]struct{}{1: {}}, busy: map[int64]bool{3: true}, waiting: map[int64]int{3: 3}, wants: 2, wantsBinding: 2},
		{name: "home and 3 failed", current: 3, excluded: map[int64]struct{}{1: {}, 3: {}}, wants: 2, wantsBinding: 2},
		{name: "another account type is not followed", current: 3, excluded: map[int64]struct{}{1: {}}, otherType: true, wants: 2, wantsBinding: 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, cache := seatSchedule(t, tc.current)
			if tc.homePaused {
				until := time.Now().Add(time.Minute)
				f.repo.accountsByID[1].TempUnschedulableUntil = &until
			}
			if tc.otherType {
				f.repo.accountsByID[3].Extra = nil
			}
			f.concurrencyCache.acquireResults = map[int64]bool{}
			f.concurrencyCache.loadMap = map[int64]*AccountLoadInfo{}
			for id := range tc.busy {
				f.concurrencyCache.acquireResults[id] = false
				f.concurrencyCache.loadMap[id] = &AccountLoadInfo{AccountID: id, LoadRate: 100}
			}
			f.concurrencyCache.waitCounts = tc.waiting
			ctx := WithPrefetchedStickySession(context.Background(), 1, 0, false)
			got, err := f.svc.SelectAccountWithLoadAwareness(ctx, nil, "s", affinityTestModel, tc.excluded, "", 0)
			require.NoError(t, err)
			require.Equal(t, tc.wants, got.Account.ID)
			require.Equal(t, tc.wantsWait, got.WaitPlan != nil)
			require.Equal(t, tc.wantsBinding, cache.sessionBindings["s"])
		})
	}
}
