//go:build unit

package handler

import (
	"context"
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
	require.Equal(t, []int64{seatPeer}, p.servedBy(t, "7", sessionA, firstTurn), "a helper request of the same session")
	p.cache.accountID = 0
	require.Equal(t, []int64{seatHome}, p.servedBy(t, "7", sessionB, firstTurn), "a new session still goes first to the dedicated account")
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
	key := "owner:getoken:7:" + sessionA
	// While the dedicated account answers, a parallel request of the session
	// overflows and is answered by the shared one.
	p.answer(seatHome, func() { p.cache.owners[key] = seatPeer }, seatReply{status: 200, body: seatOK})
	require.Equal(t, []int64{seatHome}, p.servedBy(t, "7", sessionA, firstTurn))
	require.Equal(t, seatPeer, p.cache.owners[key], "the late answer does not take the session back")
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
