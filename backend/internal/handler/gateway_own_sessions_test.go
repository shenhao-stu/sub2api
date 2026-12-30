//go:build unit

package handler

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/server/middleware"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

func (b *seatBinding) SetSessionAccountID(ctx context.Context, groupID int64, session string, account int64, ttl time.Duration) error {
	if strings.HasPrefix(session, "owner:") {
		if b.ownerWriteErrs > 0 {
			b.ownerWriteErrs--
			return errors.New("redis: i/o timeout")
		}
		b.owners[session] = account
		return nil
	}
	return b.stickyRollbackTestCache.SetSessionAccountID(ctx, groupID, session, account, ttl)
}

func (b *seatBinding) CompareAndBindSessionAccountID(ctx context.Context, groupID int64, session string, account int64, replaceable []int64, ttl time.Duration) (bool, error) {
	if strings.HasPrefix(session, "owner:") {
		if current := b.owners[session]; current != 0 && current != account {
			return false, nil
		}
		b.owners[session] = account
		return true, nil
	}
	return b.stickyRollbackTestCache.CompareAndBindSessionAccountID(ctx, groupID, session, account, replaceable, ttl)
}

// newOwnSessionPool is one tenant with a dedicated account (seatHome) that only
// takes its own conversations, and a shared one (seatPeer).
func newOwnSessionPool(t *testing.T) *seatPool {
	t.Helper()
	p := newSeatPool(t, 0, seatHome, seatPeer)
	p.cache.owners = map[string]int64{}
	p.accounts[0].Extra[service.AffinityTagsExtraKey] = []any{"getoken:7"}
	p.accounts[0].Extra[service.AffinityOwnSessionsExtraKey] = true
	p.answer(seatHome, nil, seatReply{status: 200, body: seatOK})
	p.answer(seatPeer, nil, seatReply{status: 200, body: seatOK})
	return p
}

const (
	firstTurn = `{"role":"user","content":"hello"}`
	nextTurn  = firstTurn + `,{"role":"assistant","content":"hi"},{"role":"user","content":"go on"}`
	sessionA  = "11111111-1111-4111-8111-111111111111"
	sessionB  = "22222222-2222-4222-8222-222222222222"
)

func (p *seatPool) turn(t *testing.T, path, user, session, messages string) *httptest.ResponseRecorder {
	t.Helper()
	return p.turnWith(t, path, user, session, messages, "")
}

func (p *seatPool) turnWith(t *testing.T, path, user, session, messages, options string) *httptest.ResponseRecorder {
	t.Helper()
	p.upstream.seen = nil
	metadata := ""
	if session != "" {
		metadata = fmt.Sprintf(`"metadata":{"user_id":"user_%s_account__session_%s"},`, strings.Repeat("a", 64), session)
	}
	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequest(http.MethodPost, path, strings.NewReader(
		fmt.Sprintf(`{"model":"claude-opus-4-6","max_tokens":16,%s%s"messages":[%s]}`, options, metadata, messages)))
	c.Request.Header.Set("Content-Type", "application/json")
	c.Request = c.Request.WithContext(service.WithAccountAffinityTags(c.Request.Context(), []string{"getoken:" + user}))
	gid := p.group.ID
	c.Set(string(middleware.ContextKeyAPIKey), &service.APIKey{
		ID: 9710, UserID: 9711, GroupID: &gid, Group: p.group, User: &service.User{ID: 9711, Balance: 100}})
	c.Set(string(middleware.ContextKeyUser), middleware.AuthSubject{UserID: 9711})
	if strings.HasSuffix(path, "count_tokens") {
		p.handler.CountTokens(c)
	} else {
		p.handler.Messages(c)
	}
	return rec
}

func (p *seatPool) servedBy(t *testing.T, user, session, messages string) []int64 {
	t.Helper()
	require.Equal(t, http.StatusOK, p.turn(t, "/v1/messages", user, session, messages).Code)
	return p.upstream.seen
}

func TestDedicatedAccountTakesNewAndOwnConversations(t *testing.T) {
	p := newOwnSessionPool(t)
	require.Equal(t, []int64{seatHome}, p.servedBy(t, "7", sessionA, firstTurn))
	p.cache.accountID = 0 // idle for more than the hour a binding lives
	require.Equal(t, []int64{seatHome}, p.servedBy(t, "7", sessionA, nextTurn))
	p.cache.accountID = 0
	require.Equal(t, []int64{seatPeer}, p.servedBy(t, "8", sessionA, firstTurn), "another tenant never sees it")
}

func TestDedicatedAccountLeavesSharedConversationsAlone(t *testing.T) {
	p := newOwnSessionPool(t)
	p.accounts[0].Schedulable = false
	require.Equal(t, []int64{seatPeer}, p.servedBy(t, "7", sessionA, firstTurn))
	p.accounts[0].Schedulable = true

	p.cache.accountID = 0
	require.Equal(t, []int64{seatPeer}, p.servedBy(t, "7", sessionA, nextTurn), "idle for more than an hour")
	p.cache.accountID = 0
	require.Equal(t, []int64{seatHome}, p.servedBy(t, "7", sessionA, firstTurn), "the same words with nothing answered yet")
	p.cache.accountID = 0
	require.Equal(t, []int64{seatPeer}, p.servedBy(t, "7", sessionA, nextTurn), "which does not make the shared history its own")
	p.cache.accountID = 0
	require.Equal(t, []int64{seatHome}, p.servedBy(t, "7", sessionB, firstTurn), "a new session still goes first to the dedicated account")
}

// A client sends some helper requests over and over with the same opening, each
// without any earlier answer. One failure must not keep all later ones away.
func TestRepeatedHelperReturnsAfterAFailover(t *testing.T) {
	p := newOwnSessionPool(t)
	require.Equal(t, []int64{seatHome}, p.servedBy(t, "7", sessionA, agentTurn))
	p.answer(seatHome, nil, seatReply{status: 502, body: seatLinkError})
	rec := p.turn(t, "/v1/messages", "7", sessionA, agentTurn)
	require.Equal(t, http.StatusOK, rec.Code)
	require.Equal(t, seatPeer, p.upstream.seen[len(p.upstream.seen)-1])
	p.answer(seatHome, nil, seatReply{status: 200, body: seatOK})
	require.Equal(t, []int64{seatHome}, p.servedBy(t, "7", sessionA, agentTurn), "the next one")
	require.Equal(t, []int64{seatPeer}, p.servedBy(t, "7", sessionA, agentNext), "history the shared account may have written")
	require.Equal(t, []int64{seatHome}, p.servedBy(t, "7", sessionA, agentTurn), "and every later one")
}

func TestDedicatedAccountIsNoFailoverForSharedConversations(t *testing.T) {
	p := newOwnSessionPool(t)
	p.cache.owners["owner:getoken:7:"+sessionA] = seatPeer
	p.answer(seatPeer, nil, seatReply{status: 502, body: seatLinkError})
	require.NotEqual(t, http.StatusOK, p.turn(t, "/v1/messages", "7", sessionA, nextTurn).Code)
	require.NotContains(t, p.upstream.seen, seatHome)
}

func TestDedicatedAccountRefusesHistoryOfUnknownOrigin(t *testing.T) {
	p := newOwnSessionPool(t)
	require.Equal(t, []int64{seatPeer}, p.servedBy(t, "7", sessionA, nextTurn), "no record")
	p.cache.accountID = 0
	require.Equal(t, []int64{seatPeer}, p.servedBy(t, "7", "", nextTurn), "no session")
	p.cache.accountID = 0
	require.Equal(t, []int64{seatHome}, p.servedBy(t, "7", "", firstTurn), "no session, nothing said yet")
	p.cache.accountID, p.cache.ownersErr = 0, errors.New("redis down")
	require.Equal(t, []int64{seatPeer}, p.servedBy(t, "7", sessionB, firstTurn), "record unreadable")
}

func TestConversationThatOverflowedStaysShared(t *testing.T) {
	p := newOwnSessionPool(t)
	key := ownerKey(sessionA, "hello")
	// While the dedicated account answers, a parallel request of the conversation
	// overflows and is answered by the shared one.
	p.answer(seatHome, func() { p.cache.owners[key] = seatPeer }, seatReply{status: 200, body: seatOK})
	require.Equal(t, []int64{seatHome}, p.servedBy(t, "7", sessionA, firstTurn))
	require.Equal(t, seatPeer, p.cache.owners[key], "the late answer does not take the conversation back")
	require.Equal(t, []int64{seatPeer}, p.servedBy(t, "7", sessionA, nextTurn), "even while the binding still names it")
}

// brokenStream is an answer the client has begun to read when the upstream goes away.
const brokenStream = "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"m\",\"type\":\"message\",\"role\":\"assistant\",\"model\":\"claude-opus-4-6\",\"content\":[],\"usage\":{\"input_tokens\":7,\"output_tokens\":1}}}\n\n" +
	"event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":\"half an\"}}\n\n"

func (p *seatPool) breaks(t *testing.T, account int64, session, messages string) {
	t.Helper()
	p.answer(account, nil, seatReply{status: 200, body: brokenStream, header: map[string]string{"Content-Type": "text/event-stream"}})
	rec := p.turnWith(t, "/v1/messages", "7", session, messages, `"stream":true,`)
	require.Contains(t, rec.Body.String(), "half an")
	require.Equal(t, []int64{account}, p.upstream.seen)
	p.answer(account, nil, seatReply{status: 200, body: seatOK})
	p.cache.accountID = 0
}

func TestAnswerCutShortCountsForTheConversation(t *testing.T) {
	p := newOwnSessionPool(t)
	p.breaks(t, seatHome, sessionA, firstTurn)
	require.Equal(t, []int64{seatHome}, p.servedBy(t, "7", sessionA, nextTurn), "its own first answer broke off")

	p.accounts[0].Schedulable = false
	p.cache.accountID = 0
	p.breaks(t, seatPeer, sessionA, nextTurn)
	p.accounts[0].Schedulable = true
	require.Equal(t, []int64{seatPeer}, p.servedBy(t, "7", sessionA, nextTurn), "the shared account's half answer is in the history")
}

func TestPrefillIsNoHistory(t *testing.T) {
	p := newOwnSessionPool(t)
	require.Equal(t, []int64{seatHome}, p.servedBy(t, "7", sessionA, firstTurn+`,{"role":"assistant","content":"{"}`))
}

func TestTokenCountsFollowTheSameRule(t *testing.T) {
	p := newOwnSessionPool(t)
	p.cache.owners["owner:getoken:7:"+sessionA] = seatPeer
	p.cache.accountID = seatHome
	p.turn(t, "/v1/messages/count_tokens", "7", sessionA, nextTurn)
	require.Equal(t, []int64{seatPeer}, p.upstream.seen)
}

func TestDedicatedAccountWithoutTheOptionIsUnchanged(t *testing.T) {
	p := newOwnSessionPool(t)
	delete(p.accounts[0].Extra, service.AffinityOwnSessionsExtraKey)
	p.cache.owners["owner:getoken:7:"+sessionA] = seatPeer
	require.Equal(t, []int64{seatHome}, p.servedBy(t, "7", sessionA, nextTurn))
}

func ownerKey(session, opening string) string {
	sum := sha256.Sum256([]byte(opening))
	return fmt.Sprintf("owner:getoken:7:%s:%x", session, sum[:12])
}

const (
	agentTurn = `{"role":"user","content":[{"type":"text","text":"<system-reminder>today</system-reminder>"},{"type":"text","text":"look at the tests"}]}`
	agentNext = `{"role":"user","content":[{"type":"text","text":"<system-reminder>tomorrow</system-reminder>"},{"type":"text","text":"look at the tests","cache_control":{"type":"ephemeral"}}]},{"role":"assistant","content":"ok"},{"role":"user","content":"and now"}`
)

// sharedSession is a session whose main conversation a shared account answers.
func sharedSession(t *testing.T) *seatPool {
	t.Helper()
	p := newOwnSessionPool(t)
	p.accounts[0].Schedulable = false
	require.Equal(t, []int64{seatPeer}, p.servedBy(t, "7", sessionA, firstTurn))
	p.accounts[0].Schedulable = true
	require.Equal(t, seatPeer, p.cache.accountID)
	return p
}

func TestNewConversationOfASharedSessionStartsOnTheDedicatedAccount(t *testing.T) {
	p := sharedSession(t)
	require.Equal(t, []int64{seatHome}, p.servedBy(t, "7", sessionA, agentTurn), "a sub-agent begins")
	require.Equal(t, []int64{seatHome}, p.servedBy(t, "7", sessionA, agentNext), "and goes on, whatever reminder precedes it")
	require.Equal(t, seatPeer, p.cache.accountID, "the binding of the shared conversations is untouched")
	require.Equal(t, []int64{seatPeer}, p.servedBy(t, "7", sessionA, nextTurn), "the main conversation stays where it was")
	require.Equal(t, seatPeer, p.cache.owners["owner:getoken:7:"+sessionA], "the session still counts as mixed")
	require.Equal(t, []int64{seatPeer}, p.servedBy(t, "7", sessionA, strings.Replace(nextTurn, "hello", "hello again", 1)), "history without a record of its own")
}

func TestOneOverflowDoesNotTakeTheSessionAway(t *testing.T) {
	p := newOwnSessionPool(t)
	require.Equal(t, []int64{seatHome}, p.servedBy(t, "7", sessionA, firstTurn))
	p.slots.refuse[seatHome], p.slots.waiting = 1, map[int64]int{seatHome: 99}
	p.slots.onRefuse = func(int64) { p.slots.refuse[seatHome] = 1 }
	require.Equal(t, []int64{seatPeer}, p.servedBy(t, "7", sessionA, agentTurn), "a sub-agent finds the account full")
	p.slots.refuse[seatHome], p.slots.waiting, p.slots.onRefuse = 0, nil, nil
	require.Equal(t, []int64{seatPeer}, p.servedBy(t, "7", sessionA, agentNext), "its history is the shared account's")
	require.Equal(t, []int64{seatHome}, p.servedBy(t, "7", sessionA, nextTurn), "the main conversation never left")
}

func TestOpeningIsWhatTheUserSaid(t *testing.T) {
	inline := func(day, words string) string {
		return fmt.Sprintf(`{"role":"user","content":"<system-reminder>%s</system-reminder>%s"}`, day, words)
	}
	image := func(day string) string {
		return fmt.Sprintf(`{"role":"user","content":[{"type":"text","text":"<system-reminder>%s</system-reminder>"},{"type":"image","source":{"type":"base64","media_type":"image/png","data":"AAAA"}}]}`, day)
	}
	const more = `,{"role":"assistant","content":"hi"},{"role":"user","content":"go on"}`
	for name, openings := range map[string][3]string{
		"reminder in the same text": {inline("today", "hello"), inline("tomorrow", "hello"), inline("today", "hello")},
		"spaces":                    {inline("a", "hello"), inline("a", `hello\n`), inline("a", "hello")},
		"no words":                  {image("a"), image("b"), image("a")},
	} {
		p := newOwnSessionPool(t)
		require.Equal(t, []int64{seatHome}, p.servedBy(t, "7", sessionA, openings[0]), name)
		require.Equal(t, []int64{seatHome}, p.servedBy(t, "7", sessionA, openings[1]+more), name)
		p.accounts[0].Schedulable = false
		require.Equal(t, []int64{seatPeer}, p.servedBy(t, "7", sessionA, openings[1]+more), name)
		p.accounts[0].Schedulable = true
		p.cache.accountID = 0
		require.Equal(t, []int64{seatPeer}, p.servedBy(t, "7", sessionA, openings[2]+more), name)
	}
}

// A helper request answered by the dedicated account says nothing about the
// history another conversation of that session brings along.
func TestHelperDoesNotVouchForTheSession(t *testing.T) {
	p := newOwnSessionPool(t)
	require.Equal(t, []int64{seatHome}, p.servedBy(t, "7", sessionA, agentTurn))
	require.Equal(t, []int64{seatPeer}, p.servedBy(t, "7", sessionA, nextTurn))
}

// full refuses every slot of the dedicated account; the queue has room.
func (p *seatPool) full() {
	p.slots.refuse[seatHome] = 1
	p.slots.onRefuse = func(id int64) { p.slots.refuse[id] = 1 }
}

func TestNewConversationDoesNotQueueForTheDedicatedAccount(t *testing.T) {
	p := sharedSession(t)
	p.full()
	began := time.Now()
	require.Equal(t, []int64{seatPeer}, p.servedBy(t, "7", sessionA, agentTurn))
	require.Less(t, time.Since(began), time.Second)
	require.Equal(t, seatPeer, p.cache.accountID)
}

func TestNewConversationDoesNotQueueInItsOwnSessionEither(t *testing.T) {
	p := newOwnSessionPool(t)
	require.Equal(t, []int64{seatHome}, p.servedBy(t, "7", sessionA, firstTurn))
	require.Equal(t, seatHome, p.cache.accountID)
	p.full()
	began := time.Now()
	require.Equal(t, []int64{seatPeer}, p.servedBy(t, "7", sessionA, agentTurn))
	require.Less(t, time.Since(began), time.Second)
}

func TestBusyDedicatedAccountYieldsInsteadOfFailing(t *testing.T) {
	p := newOwnSessionPool(t)
	require.Equal(t, []int64{seatHome}, p.servedBy(t, "7", sessionA, firstTurn))
	p.handler.cfg.Gateway.Scheduling.StickySessionWaitTimeout = 200 * time.Millisecond
	p.full()
	require.Equal(t, []int64{seatPeer}, p.servedBy(t, "7", sessionA, nextTurn), "no slot in time")
	p.slots.refuse[seatHome], p.slots.onRefuse = 0, nil
	require.Equal(t, []int64{seatPeer}, p.servedBy(t, "7", sessionA, nextTurn), "the shared account has answered in it")
}

func TestOwnConversationWaitsForItsPlace(t *testing.T) {
	p := newOwnSessionPool(t)
	require.Equal(t, []int64{seatHome}, p.servedBy(t, "7", sessionA, firstTurn))
	p.slots.refuse[seatHome], p.slots.waiting = 2, map[int64]int{seatHome: 4} // more than other accounts queue
	require.Equal(t, []int64{seatHome}, p.servedBy(t, "7", sessionA, nextTurn))
}

func TestWaitingConversationLeavesTheSharedBinding(t *testing.T) {
	p := sharedSession(t)
	require.Equal(t, []int64{seatHome}, p.servedBy(t, "7", sessionA, agentTurn))
	p.slots.refuse[seatHome] = 2
	require.Equal(t, []int64{seatHome}, p.servedBy(t, "7", sessionA, agentNext))
	require.Equal(t, seatPeer, p.cache.accountID)
}

// The client may interrupt an answer and send the next turn, with half of it,
// while the gateway still reads the rest.
func TestConversationIsClaimedBeforeItIsSent(t *testing.T) {
	p := newOwnSessionPool(t)
	require.Equal(t, []int64{seatHome}, p.servedBy(t, "7", sessionA, firstTurn))
	p.accounts[0].Schedulable = false
	answer, atDispatch := p.upstream.responses[seatPeer], int64(0)
	p.upstream.responses[seatPeer] = func() *http.Response {
		atDispatch = p.cache.owners[ownerKey(sessionA, "hello")]
		return answer()
	}
	require.Equal(t, []int64{seatPeer}, p.servedBy(t, "7", sessionA, nextTurn))
	require.Equal(t, seatPeer, atDispatch)
}

func TestFailedClaimIsRepeatedAfterTheAnswer(t *testing.T) {
	p := newOwnSessionPool(t)
	require.Equal(t, []int64{seatHome}, p.servedBy(t, "7", sessionA, firstTurn))
	p.accounts[0].Schedulable = false
	p.cache.ownerWriteErrs = 1
	require.Equal(t, []int64{seatPeer}, p.servedBy(t, "7", sessionA, nextTurn))
	p.accounts[0].Schedulable = true
	require.Equal(t, []int64{seatPeer}, p.servedBy(t, "7", sessionA, nextTurn))
}

// opensAfter keeps the dedicated account full for a while.
func (p *seatPool) opensAfter(wait time.Duration) {
	until := time.Now().Add(wait)
	p.slots.acquire = func(_ context.Context, id int64) (bool, error) { return id != seatHome || time.Now().After(until), nil }
}

func TestBusyDedicatedAccountIsStillThereWhenNobodyElseIs(t *testing.T) {
	for name, messages := range map[string]string{"own": nextTurn, "new": agentTurn} {
		p := newOwnSessionPool(t)
		require.Equal(t, []int64{seatHome}, p.servedBy(t, "7", sessionA, firstTurn))
		p.accounts[1].Schedulable = false
		p.handler.quotaWait = newQuotaAdmissionWait("*") // must not wait for the others instead
		p.handler.cfg.Gateway.Scheduling.StickySessionWaitTimeout = 300 * time.Millisecond
		p.opensAfter(400 * time.Millisecond)
		rec := p.turnWith(t, "/v1/messages", "7", sessionA, messages, "")
		require.Equal(t, http.StatusOK, rec.Code, name)
		require.Equal(t, []int64{seatHome}, p.upstream.seen, name)
	}
}

func newOwnSessionPool3(t *testing.T) *seatPool {
	t.Helper()
	p := newSeatPool(t, 0, seatHome, seatPeer, seatThird)
	p.cache.owners = map[string]int64{}
	p.accounts[0].Extra[service.AffinityTagsExtraKey] = []any{"getoken:7"}
	p.accounts[0].Extra[service.AffinityOwnSessionsExtraKey] = true
	for _, id := range []int64{seatHome, seatPeer, seatThird} {
		p.answer(id, nil, seatReply{status: 200, body: seatOK})
	}
	return p
}

// sharedSession3 is sharedSession with a third account the scheduler would now
// rather use than the one the session is bound to.
func sharedSession3(t *testing.T) *seatPool {
	t.Helper()
	p := newOwnSessionPool3(t)
	p.accounts[0].Schedulable = false
	require.Equal(t, []int64{seatPeer}, p.servedBy(t, "7", sessionA, firstTurn))
	p.accounts[0].Schedulable = true
	p.accounts[1].Priority, p.accounts[2].Priority = 5, 1
	return p
}

func TestYieldingConversationFindsTheFreeAccount(t *testing.T) {
	p := sharedSession3(t)
	require.Equal(t, []int64{seatHome}, p.servedBy(t, "7", sessionA, agentTurn))
	p.handler.cfg.Gateway.Scheduling.StickySessionWaitTimeout = 200 * time.Millisecond
	p.slots.acquire = func(_ context.Context, id int64) (bool, error) { return id == seatThird, nil }
	require.Equal(t, []int64{seatThird}, p.servedBy(t, "7", sessionA, agentNext))
}

func TestFullQueueStillYieldsWhenAPlaceOpens(t *testing.T) {
	p := newOwnSessionPool(t)
	require.Equal(t, []int64{seatHome}, p.servedBy(t, "7", sessionA, firstTurn))
	scheduling := &p.handler.cfg.Gateway.Scheduling
	scheduling.FallbackWaitTimeout, scheduling.FallbackMaxWaiting = 200*time.Millisecond, 100
	p.slots.waiting = map[int64]int{seatHome: 5}
	asked := 0
	p.slots.acquire = func(_ context.Context, id int64) (bool, error) {
		if id == seatPeer {
			asked++
		}
		return id == seatPeer && asked > 1, nil
	}
	require.Equal(t, []int64{seatPeer}, p.servedBy(t, "7", sessionA, nextTurn))
}

func TestDeadlineInsideTheSlotCallYieldsToo(t *testing.T) {
	p := newOwnSessionPool(t)
	require.Equal(t, []int64{seatHome}, p.servedBy(t, "7", sessionA, firstTurn))
	p.handler.cfg.Gateway.Scheduling.StickySessionWaitTimeout = 200 * time.Millisecond
	asked := 0
	p.slots.acquire = func(ctx context.Context, id int64) (bool, error) {
		if id != seatHome {
			return true, nil
		}
		if asked++; asked < 3 {
			return false, nil
		}
		<-ctx.Done()
		return false, ctx.Err()
	}
	require.Equal(t, []int64{seatPeer}, p.servedBy(t, "7", sessionA, nextTurn))
}

func TestDedicatedAccountNeverMovesTheSharedBinding(t *testing.T) {
	t.Run("a place opens a moment later", func(t *testing.T) {
		p := sharedSession3(t)
		p.slots.waiting = map[int64]int{seatPeer: 3}
		looked := false
		p.slots.acquire = func(_ context.Context, id int64) (bool, error) {
			again := looked
			looked = looked || id == seatHome
			return id == seatHome && again || id == seatThird, nil
		}
		require.Equal(t, []int64{seatHome}, p.servedBy(t, "7", sessionA, agentTurn))
		p.slots.acquire, p.slots.waiting = nil, nil
		require.Equal(t, []int64{seatPeer}, p.servedBy(t, "7", sessionA, nextTurn))
	})
	t.Run("it does not carry the model", func(t *testing.T) {
		p := sharedSession3(t)
		p.accounts[0].Credentials["model_mapping"] = map[string]any{"claude-sonnet-4-5": "claude-sonnet-4-5"}
		p.accounts[1].Extra, p.accounts[2].Extra = map[string]any{}, map[string]any{}
		require.Equal(t, []int64{seatPeer}, p.servedBy(t, "7", sessionA, agentTurn))
		require.Equal(t, []int64{seatPeer}, p.servedBy(t, "7", sessionA, nextTurn))
	})
}

// A move away from the account that holds the cache is charged as cached input.
// A new conversation has no cache, whatever its session is bound to.
func TestSwitchDiscountFollowsTheConversation(t *testing.T) {
	for name, tc := range map[string]struct {
		before, messages string
		input, cached    int
	}{
		"own": {agentTurn, agentNext, 0, 7},
		"new": {"", agentTurn, 7, 0},
	} {
		p := sharedSession3(t)
		if tc.before != "" {
			require.Equal(t, []int64{seatHome}, p.servedBy(t, "7", sessionA, tc.before), name)
		}
		p.accounts[1].Schedulable = false
		p.answer(seatHome, nil, seatReply{status: 502, body: seatLinkError})
		require.Equal(t, []int64{seatHome, seatThird}, p.servedBy(t, "7", sessionA, tc.messages), name)
		rows := p.usage.snapshot()
		last := rows[len(rows)-1]
		require.Equal(t, []int{tc.input, tc.cached}, []int{last.InputTokens, last.CacheReadTokens}, name)
	}
}
