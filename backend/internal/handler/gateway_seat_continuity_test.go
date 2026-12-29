//go:build unit

package handler

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/model"
	middleware "github.com/Wei-Shaw/sub2api/internal/server/middleware"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

const (
	seatGroup = int64(9700)
	seatHome  = int64(9701)
	seatPeer  = int64(9702)
	seatThird = int64(9703)

	seatOK        = `{"id":"msg_1","type":"message","role":"assistant","model":"claude-opus-4-6","content":[{"type":"text","text":"ok"}],"stop_reason":"end_turn","usage":{"input_tokens":7,"output_tokens":3}}`
	seatLinkError = `{"type":"error","error":{"type":"api_error","message":"temporary 502"}}`
	seatBadInput  = `{"type":"error","error":{"type":"invalid_request_error","message":"bad input"}}`
)

// seatSlots refuses the first slot requests of an account, then grants them.
type seatSlots struct {
	fakeConcurrencyCache
	refuse   map[int64]int
	waiting  map[int64]int
	acquire  func(ctx context.Context, accountID int64) (bool, error) // decides instead of refuse
	onRefuse func(accountID int64)
	onGrant  func(accountID int64)
}

func (s *seatSlots) AcquireAccountSlot(ctx context.Context, accountID int64, _ int, _ string) (bool, error) {
	if s.acquire != nil {
		return s.acquire(ctx, accountID)
	}
	if s.refuse[accountID] == 0 {
		if s.onGrant != nil {
			s.onGrant(accountID)
		}
		return true, nil
	}
	s.refuse[accountID]--
	if s.onRefuse != nil {
		s.onRefuse(accountID)
	}
	return false, nil
}

func (s *seatSlots) GetAccountWaitingCount(_ context.Context, accountID int64) (int, error) {
	return s.waiting[accountID], nil
}

// seatSnapshot lists accounts the way the scheduler's snapshot does: without the
// passthrough flag, which only the full account carries.
type seatSnapshot struct{ fakeSchedulerCache }

func (s *seatSnapshot) GetSnapshot(context.Context, service.SchedulerBucket) ([]*service.Account, bool, error) {
	out := make([]*service.Account, 0, len(s.accounts))
	for _, account := range s.accounts {
		projected := *account
		projected.Extra = map[string]any{}
		for _, key := range []string{service.AffinityTagsExtraKey, service.AffinityOwnSessionsExtraKey} {
			if value, ok := account.Extra[key]; ok {
				projected.Extra[key] = value
			}
		}
		out = append(out, &projected)
	}
	return out, true, nil
}

// seatBinding is the conversation's binding; afterRead runs once, after the
// lookup at the start of a request.
type seatBinding struct {
	stickyRollbackTestCache
	afterRead      func()
	owners         map[string]int64 // conversation owners, kept apart from the binding
	ownersErr      error
	ownerWriteErrs int // writes of an owner that still fail
}

func (b *seatBinding) GetSessionAccountID(ctx context.Context, groupID int64, session string) (int64, error) {
	if strings.HasPrefix(session, "owner:") {
		if id, ok := b.owners[session]; ok || b.ownersErr != nil {
			return id, b.ownersErr
		}
		return 0, service.ErrStickySessionNotFound
	}
	id, err := b.stickyRollbackTestCache.GetSessionAccountID(ctx, groupID, session)
	if hook := b.afterRead; hook != nil {
		b.afterRead = nil
		hook()
	}
	return id, err
}

// seatLimits records every write that would keep an account from being chosen.
type seatLimits struct {
	service.AccountRepository
	writes []string
}

func (l *seatLimits) note(kind string, id int64) error {
	l.writes = append(l.writes, fmt.Sprint(kind, " ", id))
	return nil
}

func (l *seatLimits) SetError(_ context.Context, id int64, _ string) error {
	return l.note("error", id)
}
func (l *seatLimits) SetSchedulable(_ context.Context, id int64, _ bool) error {
	return l.note("schedulable", id)
}
func (l *seatLimits) SetRateLimited(_ context.Context, id int64, _ time.Time) error {
	return l.note("rate_limited", id)
}
func (l *seatLimits) SetModelRateLimit(_ context.Context, id int64, _ string, _ time.Time, _ ...string) error {
	return l.note("model_rate_limited", id)
}
func (l *seatLimits) SetOverloaded(_ context.Context, id int64, _ time.Time) error {
	return l.note("overloaded", id)
}
func (l *seatLimits) SetTempUnschedulable(_ context.Context, id int64, _ time.Time, _ string) error {
	return l.note("paused", id)
}

// seatPool is one conversation in front of several native relay accounts.
type seatPool struct {
	cache    *seatBinding
	upstream *stickyWritebackUpstream
	slots    *seatSlots
	limits   *seatLimits
	usage    *compositePoolUsageLogRepo
	charges  *compatStreamUsageBillingRepo
	accounts []*service.Account
	handler  *GatewayHandler
	group    *service.Group
	stream   bool
}

func newSeatPool(t *testing.T, bound int64, ids ...int64) *seatPool {
	t.Helper()
	gin.SetMode(gin.TestMode)
	p := &seatPool{
		cache:    &seatBinding{stickyRollbackTestCache: stickyRollbackTestCache{stickyWritebackCache: stickyWritebackCache{accountID: bound}}},
		upstream: &stickyWritebackUpstream{responses: map[int64]func() *http.Response{}},
		slots:    &seatSlots{refuse: map[int64]int{}},
		limits:   &seatLimits{},
		usage:    &compositePoolUsageLogRepo{},
		charges:  &compatStreamUsageBillingRepo{},
		group: &service.Group{
			ID: seatGroup, Hydrated: true, Platform: service.PlatformAnthropic, Status: service.StatusActive,
			RateMultiplier: 1, SubscriptionType: service.SubscriptionTypeStandard,
		},
	}
	rate := 0.1
	for i, id := range ids {
		p.accounts = append(p.accounts, &service.Account{
			ID: id, Platform: service.PlatformAnthropic, Type: service.AccountTypeAPIKey, Status: service.StatusActive,
			Schedulable: true, Concurrency: 5, Priority: i, RateMultiplier: &rate,
			// The pause rules every seat has in production.
			Credentials: map[string]any{"api_key": "test-key", "temp_unschedulable_enabled": true, "temp_unschedulable_rules": []any{
				map[string]any{"error_code": 503, "duration_minutes": 60, "scope": "account", "keywords": []any{"upstream_authentication_latched"}},
				map[string]any{"error_code": 503, "duration_minutes": 1, "scope": "account", "keywords": []any{"native_initialize_not_ready_no_dispatch", "native_not_ready"}},
				map[string]any{"error_code": 502, "duration_minutes": 1, "scope": "account", "keywords": []any{"native_stream_incomplete", "native_transport_error"}},
			}},
			Extra:         map[string]any{"anthropic_passthrough": true},
			AccountGroups: []service.AccountGroup{{AccountID: id, GroupID: seatGroup}},
		})
	}
	cfg := &config.Config{}
	cfg.Gateway.Scheduling.LoadBatchEnabled = true
	cfg.Gateway.Scheduling.StickySessionMaxWaiting = 3
	cfg.Gateway.Scheduling.StickySessionWaitTimeout = 5e9
	concurrency := service.NewConcurrencyService(p.slots)
	gateway := service.NewGatewayService(
		nil, &fakeGroupRepo{group: p.group}, p.usage, p.charges, nil, nil, nil, p.cache, cfg,
		service.NewSchedulerSnapshotService(&seatSnapshot{fakeSchedulerCache{accounts: p.accounts}}, nil, nil, nil, nil),
		concurrency, service.NewBillingService(cfg, nil), service.NewRateLimitService(p.limits, nil, cfg, nil, nil), nil, nil, p.upstream,
		&service.DeferredService{}, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil,
	)
	billing := service.NewBillingCacheService(newHandlerInflightCache(100), nil, nil, nil, nil, nil, cfg, nil)
	t.Cleanup(billing.Stop)
	p.handler = &GatewayHandler{
		gatewayService: gateway, billingCacheService: billing, cfg: cfg, maxAccountSwitches: 10,
		concurrencyHelper: NewConcurrencyHelper(concurrency, SSEPingFormatClaude, 0),
	}
	return p
}

// answer scripts what an account says, one entry per request it receives. The
// last entry repeats. The hook runs once the answer has been read.
func (p *seatPool) answer(accountID int64, hook func(), replies ...seatReply) {
	n := 0
	p.upstream.responses[accountID] = func() *http.Response {
		reply := replies[min(n, len(replies)-1)]
		n++
		finish := func() {}
		if hook != nil {
			finish = hook
		}
		header := http.Header{"Content-Type": []string{"application/json"}}
		for k, v := range reply.header {
			header.Set(k, v)
		}
		return &http.Response{StatusCode: reply.status, Header: header, Body: &stickyWritebackBody{Reader: io.Reader(strings.NewReader(reply.body)), finish: finish}}
	}
}

type seatReply struct {
	status int
	body   string
	header map[string]string
}

// charged lists the accounts whose answers were recorded and debited.
func (p *seatPool) charged(t *testing.T) []int64 {
	t.Helper()
	ids := []int64{}
	for _, row := range p.usage.snapshot() {
		ids = append(ids, row.AccountID)
	}
	debits := []int64{}
	for _, cmd := range p.charges.commands {
		debits = append(debits, cmd.AccountID)
	}
	require.Equal(t, ids, debits, "one debit for each usage row")
	return ids
}

func (p *seatPool) send(t *testing.T) *httptest.ResponseRecorder {
	t.Helper()
	p.upstream.seen = nil
	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(
		fmt.Sprintf(`{"model":"claude-opus-4-6","max_tokens":16,"stream":%t,"messages":[{"role":"user","content":"seat continuity"}]}`, p.stream)))
	c.Request.Header.Set("Content-Type", "application/json")
	gid := p.group.ID
	c.Set(string(middleware.ContextKeyAPIKey), &service.APIKey{
		ID: 9710, UserID: 9711, GroupID: &gid, Group: p.group, User: &service.User{ID: 9711, Balance: 100}})
	c.Set(string(middleware.ContextKeyUser), middleware.AuthSubject{UserID: 9711})
	p.handler.Messages(c)
	return rec
}

// A burst fills the bound account's queue and one request moves the
// conversation to a free peer. The requests still waiting for the old account
// must not pull the conversation back when their slot frees: each pull costs
// a full rewrite of the prompt cache on the next turn.
func TestSeatWaiterDoesNotPullTheConversationBack(t *testing.T) {
	p := newSeatPool(t, seatHome, seatHome, seatPeer)
	p.answer(seatHome, nil, seatReply{status: 200, body: seatOK})
	p.answer(seatPeer, nil, seatReply{status: 200, body: seatOK})
	p.slots.refuse[seatHome] = 2 // selection, then the immediate try of the wait
	p.slots.onRefuse = func(int64) {
		if p.slots.refuse[seatHome] == 0 {
			p.cache.accountID = seatPeer // another request of this conversation overflowed
		}
	}

	require.Equal(t, http.StatusOK, p.send(t).Code)
	require.Equal(t, []int64{seatHome}, p.upstream.seen, "the waiting request keeps its own place")
	require.Equal(t, seatPeer, p.cache.accountID, "the conversation stays where it was moved to")

	require.Equal(t, http.StatusOK, p.send(t).Code)
	require.Equal(t, []int64{seatPeer}, p.upstream.seen)
}

// A waiter still restores a binding that expired while it waited.
func TestSeatWaiterRestoresAMissingBinding(t *testing.T) {
	p := newSeatPool(t, seatHome, seatHome, seatPeer)
	bound := int64(-1)
	p.answer(seatHome, func() { bound = p.cache.accountID }, seatReply{status: 200, body: seatOK})
	p.slots.refuse[seatHome] = 2
	p.slots.onRefuse = func(int64) { p.cache.accountID = 0 }
	require.Equal(t, http.StatusOK, p.send(t).Code)
	require.Equal(t, seatHome, bound, "bound before the answer")
	require.Equal(t, seatHome, p.cache.accountID)
}

// Two requests of one conversation run on the same account when it fails. The
// first moves the conversation to a peer; the second reads the binding again
// and follows, instead of opening a third copy of the prompt cache.
func TestSeatFailoverFollowsTheConversation(t *testing.T) {
	p := newSeatPool(t, seatHome, seatHome, seatThird, seatPeer)
	p.answer(seatHome, func() { p.cache.accountID = seatPeer }, seatReply{status: 502, body: seatLinkError})
	p.answer(seatThird, nil, seatReply{status: 200, body: seatOK})
	p.answer(seatPeer, nil, seatReply{status: 200, body: seatOK})

	require.Equal(t, http.StatusOK, p.send(t).Code)
	require.Equal(t, []int64{seatHome, seatPeer}, p.upstream.seen)
	require.Equal(t, seatPeer, p.cache.accountID)
}

// The account the conversation moved to may have failed for this request too.
func TestSeatFailoverLeavesAFailedPeer(t *testing.T) {
	p := newSeatPool(t, seatHome, seatHome, seatPeer, seatThird)
	p.answer(seatHome, nil, seatReply{status: 502, body: seatLinkError})
	p.answer(seatPeer, func() { p.cache.accountID = seatPeer }, seatReply{status: 502, body: seatLinkError})
	p.answer(seatThird, nil, seatReply{status: 200, body: seatOK})

	require.Equal(t, http.StatusOK, p.send(t).Code)
	require.Equal(t, []int64{seatHome, seatPeer, seatThird}, p.upstream.seen)
	require.Equal(t, seatThird, p.cache.accountID)
}

// The account was paused after the request read its binding, and another request
// has moved the conversation. Dropping the old binding must not drop the new one.
func TestSeatPauseKeepsTheBindingOfAParallelRequest(t *testing.T) {
	p := newSeatPool(t, seatHome, seatHome, seatThird, seatPeer)
	until := time.Now().Add(time.Minute)
	p.accounts[0].TempUnschedulableUntil = &until
	p.cache.afterRead = func() { p.cache.accountID = seatPeer }
	p.answer(seatThird, nil, seatReply{status: 200, body: seatOK})
	p.answer(seatPeer, nil, seatReply{status: 200, body: seatOK})

	require.Equal(t, http.StatusOK, p.send(t).Code)
	require.Equal(t, []int64{seatPeer}, p.upstream.seen)
	require.Equal(t, seatPeer, p.cache.accountID)
}

// A sibling bound the conversation to the peer. This request ends up there on
// its own and is then rejected for its input: that says nothing about the
// peer, and undoing a binding it did not write sends the conversation back.
func TestSeatRollbackKeepsTheBindingOfAParallelRequest(t *testing.T) {
	p := newSeatPool(t, seatHome, seatHome, seatPeer)
	p.answer(seatHome, nil, seatReply{status: 502, body: seatLinkError})
	p.answer(seatPeer, nil, seatReply{status: 400, body: seatBadInput})
	p.slots.onGrant = func(id int64) {
		if id == seatPeer {
			p.cache.accountID = seatPeer // after this request looked at the binding again
		}
	}

	require.Equal(t, http.StatusBadRequest, p.send(t).Code)
	require.Equal(t, []int64{seatHome, seatPeer}, p.upstream.seen)
	require.Equal(t, seatPeer, p.cache.accountID)
}

// Two requests start a conversation at once. The first binding stays.
func TestSeatNewConversationKeepsTheFirstBinding(t *testing.T) {
	p := newSeatPool(t, 0, seatHome, seatPeer)
	p.answer(seatHome, nil, seatReply{status: 200, body: seatOK})
	p.answer(seatPeer, nil, seatReply{status: 200, body: seatOK})
	p.slots.onGrant = func(int64) { p.cache.accountID = seatPeer }

	require.Equal(t, http.StatusOK, p.send(t).Code)
	require.Equal(t, []int64{seatHome}, p.upstream.seen)
	require.Equal(t, seatPeer, p.cache.accountID)
}

// Another request failed on both accounts and restored the old binding while the
// peer was answering this one. The peer has the prompt cache now, so the
// conversation continues there, not on the account that failed.
func TestSeatAnswerAfterAFailedAccountConfirmsTheMove(t *testing.T) {
	p := newSeatPool(t, seatHome, seatHome, seatPeer)
	p.answer(seatHome, nil, seatReply{status: 502, body: seatLinkError})
	p.answer(seatPeer, func() { p.cache.accountID = seatHome }, seatReply{status: 200, body: seatOK})

	require.Equal(t, http.StatusOK, p.send(t).Code)
	require.Equal(t, []int64{seatHome, seatPeer}, p.upstream.seen)
	require.Equal(t, seatPeer, p.cache.accountID)
}

// A conversation that moved on meanwhile is left where it is.
func TestSeatAnswerAfterAFailedAccountKeepsANewerBinding(t *testing.T) {
	p := newSeatPool(t, seatHome, seatHome, seatPeer, seatThird)
	p.answer(seatHome, nil, seatReply{status: 502, body: seatLinkError})
	p.answer(seatPeer, func() { p.cache.accountID = seatThird }, seatReply{status: 200, body: seatOK})

	require.Equal(t, http.StatusOK, p.send(t).Code)
	require.Equal(t, seatThird, p.cache.accountID)
}

// The bound account was only full, not broken. An answer from the peer does not
// take back a binding that another request has restored to it.
func TestSeatAnswerAfterAFullAccountDoesNotMoveTheConversation(t *testing.T) {
	p := newSeatPool(t, seatHome, seatHome, seatPeer)
	p.slots.refuse[seatHome], p.slots.waiting = 9, map[int64]int{seatHome: 3}
	p.answer(seatPeer, func() { p.cache.accountID = seatHome }, seatReply{status: 200, body: seatOK})

	require.Equal(t, http.StatusOK, p.send(t).Code)
	require.Equal(t, []int64{seatPeer}, p.upstream.seen)
	require.Equal(t, seatHome, p.cache.accountID)
}

func seatCapacity(code string) seatReply {
	return seatReply{status: 429, header: map[string]string{"Retry-After": "1"},
		body: `{"error":{"type":"rate_limit_error","code":"upstream_rate_limit","message":"` + code + `","details":{"upstream_type":"api_error","upstream_status":429,"retry_after":null}}}`}
}

// The relay says it has no room for another CLI before it sends anything, and it
// has already ruled out a repeat of a running request. Another seat can run it.
func TestSeatWithoutRoomHandsTheRequestOn(t *testing.T) {
	for _, code := range []string{"native_session_capacity", "native_memory_pressure"} {
		t.Run(code, func(t *testing.T) {
			p := newSeatPool(t, seatHome, seatHome, seatPeer)
			p.answer(seatHome, nil, seatCapacity(code))
			p.answer(seatPeer, nil, seatReply{status: 200, body: seatOK})

			require.Equal(t, http.StatusOK, p.send(t).Code)
			require.Equal(t, []int64{seatHome, seatPeer}, p.upstream.seen)
			require.Equal(t, seatPeer, p.cache.accountID)
			require.Empty(t, p.limits.writes, "the full seat stays open to the conversations it runs")
		})
	}
}

// What the client reads when no seat has room is unchanged.
func TestSeatsWithoutRoomAnswerAsBefore(t *testing.T) {
	const want = `{"error":{"type":"overloaded_error","code":"native_session_capacity","message":"The model relay is temporarily at capacity. Please retry shortly.","status_code":429},"type":"error"}`
	for name, ids := range map[string][]int64{"only seat": {seatHome}, "second seat full too": {seatHome, seatPeer, seatThird}} {
		t.Run(name, func(t *testing.T) {
			p := newSeatPool(t, seatHome, ids...)
			for _, id := range ids {
				p.answer(id, nil, seatCapacity("native_session_capacity"))
			}
			rec := p.send(t)
			require.Equal(t, http.StatusTooManyRequests, rec.Code)
			require.Equal(t, "1", rec.Header().Get("Retry-After"))
			require.JSONEq(t, want, rec.Body.String())
			// A full seat can hold a request for 45 seconds before it says so.
			require.Equal(t, ids[:min(2, len(ids))], p.upstream.seen)
			require.Equal(t, seatHome, p.cache.accountID)
			require.Empty(t, p.limits.writes)
		})
	}
}

// The first seat's answer stands while every later one turned the request away
// too. It does not once an attempt may have run.
func TestSeatRefusalAnswerWhenThePeerFails(t *testing.T) {
	const notReady = `{"error":{"type":"upstream_error","code":"upstream_error","message":"native_policy_not_ready_no_dispatch","details":{"upstream_type":"api_error","upstream_status":503}}}`
	for name, tc := range map[string]struct {
		peer   seatReply
		status int
		says   string
	}{
		"turned away":  {seatReply{status: 503, body: notReady}, http.StatusTooManyRequests, `"native_session_capacity"`},
		"may have run": {seatReply{status: 502, body: seatLinkError}, http.StatusBadGateway, `"upstream_error"`},
	} {
		t.Run(name, func(t *testing.T) {
			p := newSeatPool(t, seatHome, seatHome, seatPeer)
			p.answer(seatHome, nil, seatCapacity("native_session_capacity"))
			p.answer(seatPeer, nil, tc.peer)
			rec := p.send(t)
			require.Equal(t, tc.status, rec.Code, rec.Body.String())
			require.Contains(t, rec.Body.String(), tc.says)
			require.Equal(t, []int64{seatHome, seatPeer}, p.upstream.seen)
		})
	}
}

// Neither answer proves that the request is not running on this seat already.
func TestSeatBusyWithTheConversationIsNotLeft(t *testing.T) {
	for _, reply := range []seatReply{
		seatCapacity("session_busy"),
		{status: 429, body: `{"type":"error","error":{"type":"overloaded_error","code":"native_ingress_busy","message":"Relay capacity is busy; retry later."}}`},
	} {
		p := newSeatPool(t, seatHome, seatHome, seatPeer)
		p.answer(seatHome, nil, reply)
		p.answer(seatPeer, nil, seatReply{status: 200, body: seatOK})
		require.Equal(t, http.StatusTooManyRequests, p.send(t).Code)
		require.Equal(t, []int64{seatHome}, p.upstream.seen)
		require.Equal(t, seatHome, p.cache.accountID)
	}
}

const seatGatewaySays = "native_upstream_gateway_error：上游网关拒绝了这次调用，没有产生输出，也没有计入用量。可以原样重试；连续失败时请稍后再试。"

// seatGatewayRefusal is the answer of a seat that may hand a turned-away request
// on, as the seat gateway passes it (vm2api test/unit/native-relay-error.test.mjs).
func seatGatewayRefusal(details string) seatReply {
	return seatReply{status: 503, body: `{"type":"error","error":{"type":"api_error","code":"native_upstream_gateway_error","message":"` + seatGatewaySays + `","details":` + details + `}}`}
}

const seatGatewayMark = `{"upstream_type":"gateway_error","upstream_status":502,"retry":"same_request","unbilled":true}`

// seatGatewayToday is the same refusal from a seat without that permission.
func seatGatewayToday() seatReply {
	return seatReply{status: 400, body: `{"error":{"type":"invalid_request_error","code":"upstream_invalid_request","message":"` + seatGatewaySays + `","details":{"upstream_type":"api_error","upstream_status":400}}}`}
}

// The provider's gateway turned the call away and the seat proved that nothing was
// produced or counted: one other seat answers, and only its answer is charged.
func TestSeatGatewayRefusalIsAnsweredByOnePeer(t *testing.T) {
	for name, limit := range map[string]int{"usual limit": 10, "no switches left": 0} {
		t.Run(name, func(t *testing.T) {
			p := newSeatPool(t, seatHome, seatHome, seatPeer, seatThird)
			p.handler.maxAccountSwitches = limit
			p.answer(seatHome, nil, seatGatewayRefusal(seatGatewayMark))
			p.answer(seatPeer, nil, seatReply{status: 200, body: seatOK})

			require.Equal(t, http.StatusOK, p.send(t).Code)
			require.Equal(t, []int64{seatHome, seatPeer}, p.upstream.seen)
			require.Equal(t, []int64{seatPeer}, p.charged(t))
			require.Equal(t, 7, p.usage.snapshot()[0].InputTokens+p.usage.snapshot()[0].CacheReadTokens)
			require.Equal(t, 3, p.usage.snapshot()[0].OutputTokens)
			require.Equal(t, seatPeer, p.cache.accountID, "the cache is on the peer now")
			require.Empty(t, p.limits.writes, "neither the seat nor its other conversations pay for one refused call")

			require.Equal(t, http.StatusOK, p.send(t).Code)
			require.Equal(t, []int64{seatPeer}, p.upstream.seen)
			require.Equal(t, []int64{seatPeer, seatPeer}, p.charged(t))
		})
	}
}

// Without a peer, or when it is turned away too, the client reads what it reads
// today, with the production rule byte for byte: the call was refused, and the same
// request may be sent again.
func TestSeatGatewayRefusalAnswersAsBefore(t *testing.T) {
	rules := map[string]*service.ErrorPassthroughService{
		"no rules": nil,
		"production rule": service.NewErrorPassthroughService(&errorPassthroughRepoStub{rules: []*model.ErrorPassthroughRule{{
			ID: 2, Name: "client errors", Enabled: true, Priority: 60, ErrorCodes: []int{400, 422}, Keywords: []string{`"message"`}, MatchMode: "all",
			Platforms: []string{"anthropic"}, PassthroughCode: true, PassthroughBody: true,
		}}}, nil),
	}
	for ruleName, rule := range rules {
		today := newSeatPool(t, seatHome, seatHome, seatPeer)
		today.handler.errorPassthroughService = rule
		today.answer(seatHome, nil, seatGatewayToday())
		want := today.send(t)
		require.Equal(t, http.StatusBadRequest, want.Code)
		require.Contains(t, want.Body.String(), seatGatewaySays)

		for name, ids := range map[string][]int64{"only seat": {seatHome}, "peer turned away too": {seatHome, seatPeer, seatThird}} {
			t.Run(ruleName+"/"+name, func(t *testing.T) {
				p := newSeatPool(t, seatHome, ids...)
				p.handler.errorPassthroughService = rule
				for _, id := range ids {
					p.answer(id, nil, seatGatewayRefusal(seatGatewayMark))
				}
				got := p.send(t)
				require.Equal(t, want.Code, got.Code)
				require.JSONEq(t, want.Body.String(), got.Body.String())
				if rule != nil {
					require.Equal(t, want.Body.String(), got.Body.String())
				}
				require.Equal(t, want.Header(), got.Header())
				require.Equal(t, ids[:min(2, len(ids))], p.upstream.seen)
				require.Empty(t, p.charged(t))
				require.Empty(t, p.limits.writes)
				require.Equal(t, seatHome, p.cache.accountID)
			})
		}
	}
}

// A refused call takes most of a minute, so a streaming client has read pings by
// then. The move, and the answer when there is none, still fit in the same stream.
func TestSeatGatewayRefusalAfterHeartbeats(t *testing.T) {
	run := func(t *testing.T, reply seatReply, ids ...int64) (*seatPool, string) {
		p := newSeatPool(t, seatHome, ids...)
		p.stream = true
		p.handler.cfg.Gateway.StreamKeepaliveInterval = 1
		p.answer(seatHome, nil, reply)
		refused := p.upstream.responses[seatHome]
		p.upstream.responses[seatHome] = func() *http.Response {
			time.Sleep(1200 * time.Millisecond)
			return refused()
		}
		p.answer(seatPeer, nil, seatReply{status: 200, header: map[string]string{"Content-Type": "text/event-stream"}, body: "event: message_start\n" +
			`data: {"type":"message_start","message":{"id":"msg_1","type":"message","role":"assistant","content":[],"model":"claude-opus-4-6","usage":{"input_tokens":7,"output_tokens":1}}}` + "\n\n" + compatStreamUsageCompletion})
		rec := p.send(t)
		require.Equal(t, http.StatusOK, rec.Code)
		require.Contains(t, rec.Body.String(), "event: ping")
		return p, rec.Body.String()
	}
	t.Run("a peer answers", func(t *testing.T) {
		p, body := run(t, seatGatewayRefusal(seatGatewayMark), seatHome, seatPeer)
		require.Equal(t, []int64{seatHome, seatPeer}, p.upstream.seen)
		require.Contains(t, body, "event: message_stop")
		require.NotContains(t, body, "event: error")
		require.Equal(t, []int64{seatPeer}, p.charged(t))
	})
	t.Run("nobody answers", func(t *testing.T) {
		_, want := run(t, seatGatewayToday(), seatHome)
		p, got := run(t, seatGatewayRefusal(seatGatewayMark), seatHome)
		require.Contains(t, want, seatGatewaySays)
		require.Equal(t, want, got)
		require.Empty(t, p.charged(t))
	})
}

// It is counted apart from the moves after other failures, in both directions.
func TestSeatGatewayRefusalIsCountedApart(t *testing.T) {
	notReady := seatReply{status: 503, body: `{"error":{"type":"upstream_error","code":"upstream_error","message":"native_policy_not_ready_no_dispatch","details":{"upstream_type":"api_error","upstream_status":503}}}`}
	for name, replies := range map[string][2]seatReply{
		"refused first": {seatGatewayRefusal(seatGatewayMark), notReady},
		"refused later": {notReady, seatGatewayRefusal(seatGatewayMark)},
	} {
		t.Run(name, func(t *testing.T) {
			p := newSeatPool(t, seatHome, seatHome, seatPeer, seatThird)
			p.handler.maxAccountSwitches = 1
			p.answer(seatHome, nil, replies[0])
			p.answer(seatPeer, nil, replies[1])
			p.answer(seatThird, nil, seatReply{status: 200, body: seatOK})
			require.Equal(t, http.StatusOK, p.send(t).Code)
			require.Equal(t, []int64{seatHome, seatPeer, seatThird}, p.upstream.seen)
			require.Equal(t, []int64{seatThird}, p.charged(t))
		})
	}
}

// Without every part of the mark nothing is proved: the usual handling applies.
func TestSeatGatewayRefusalNeedsTheWholeMark(t *testing.T) {
	usual := newSeatPool(t, seatHome, seatHome, seatPeer, seatThird)
	usual.handler.maxAccountSwitches = 2 // all three seats, without the backoff
	for _, id := range []int64{seatHome, seatPeer, seatThird} {
		usual.answer(id, nil, seatReply{status: 503, body: `{"error":{"type":"upstream_error","code":"upstream_error","message":"unavailable"}}`})
	}
	want := usual.send(t)
	for name, reply := range map[string]seatReply{
		"no unbilled":     seatGatewayRefusal(`{"upstream_type":"gateway_error","retry":"same_request"}`),
		"unbilled string": seatGatewayRefusal(`{"unbilled":"true","retry":"same_request"}`),
		"unbilled false":  seatGatewayRefusal(`{"unbilled":false,"retry":"same_request"}`),
		"no retry":        seatGatewayRefusal(`{"unbilled":true}`),
		"other retry":     seatGatewayRefusal(`{"unbilled":true,"retry":"later"}`),
		"no details":      seatGatewayRefusal(`null`),
		"other code":      {status: 503, body: strings.Replace(seatGatewayRefusal(seatGatewayMark).body, `"native_upstream_gateway_error"`, `"native_other_error"`, 1)},
		"cut short":       {status: 503, body: strings.TrimSuffix(seatGatewayRefusal(seatGatewayMark).body, "}")},
	} {
		t.Run(name, func(t *testing.T) {
			p := newSeatPool(t, seatHome, seatHome, seatPeer, seatThird)
			p.handler.maxAccountSwitches = 2 // all three seats, without the backoff
			for _, id := range []int64{seatHome, seatPeer, seatThird} {
				p.answer(id, nil, reply)
			}
			got := p.send(t)
			require.Equal(t, usual.upstream.seen, p.upstream.seen)
			require.Equal(t, want.Code, got.Code)
			require.Equal(t, want.Body.String(), got.Body.String())
		})
	}
	t.Run("other status", func(t *testing.T) {
		p := newSeatPool(t, seatHome, seatHome, seatPeer, seatThird)
		p.handler.maxAccountSwitches = 2 // all three seats, without the backoff
		reply := seatGatewayRefusal(seatGatewayMark)
		reply.status = 502
		p.answer(seatHome, nil, reply)
		p.answer(seatPeer, nil, reply)
		p.answer(seatThird, nil, seatReply{status: 200, body: seatOK})
		require.Equal(t, http.StatusOK, p.send(t).Code)
		require.Equal(t, []int64{seatHome, seatPeer, seatThird}, p.upstream.seen, "not one of the single moves")
	})
}

// The mark means something only from a native relay account.
func TestSeatGatewayMarkFromAnotherAccountIsAnOrdinary503(t *testing.T) {
	p := newSeatPool(t, seatHome, seatHome, seatPeer)
	for _, account := range p.accounts {
		account.Extra = nil
	}
	p.handler.maxAccountSwitches = 0
	p.answer(seatHome, nil, seatGatewayRefusal(seatGatewayMark))
	p.answer(seatPeer, nil, seatReply{status: 200, body: seatOK})
	rec := p.send(t)
	require.GreaterOrEqual(t, rec.Code, 500)
	require.NotContains(t, rec.Body.String(), "native_upstream_gateway_error")
	require.Equal(t, []int64{seatHome}, p.upstream.seen)
}

// A seat whose login was refused needs no mark: its 503 moves the request already.
func TestSeatWithARefusedLoginHandsTheRequestOn(t *testing.T) {
	p := newSeatPool(t, seatHome, seatHome, seatPeer)
	p.answer(seatHome, nil, seatReply{status: 503, body: `{"error":{"type":"upstream_error","code":"upstream_error","message":"native_account_unauthorized_not_ready：该席位的官方账号登录已失效，这次请求没有执行，也没有计入用量。可以原样重试，会由其他可用账号处理。","details":{"upstream_type":"api_error","upstream_status":503}}}`})
	p.answer(seatPeer, nil, seatReply{status: 200, body: seatOK})
	require.Equal(t, http.StatusOK, p.send(t).Code)
	require.Equal(t, []int64{seatHome, seatPeer}, p.upstream.seen)
	require.Equal(t, []int64{seatPeer}, p.charged(t))
	require.Equal(t, seatPeer, p.cache.accountID)
	require.Empty(t, p.limits.writes)
}
