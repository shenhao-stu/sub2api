package service

import (
	"context"
	"errors"
	"slices"
	"time"

	"github.com/tidwall/gjson"
)

// conversationOwnerTTL outlives the one-hour sticky binding: a conversation
// picked up again days later still belongs to the account that answered it.
const conversationOwnerTTL = 30 * 24 * time.Hour

type conversationOwnerKey struct{}

// conversationOwner is what account selection knows about the history a request
// carries. accountID is the account that answered last, 0 when unrecorded.
type conversationOwner struct {
	groupID   int64
	key       string
	accountID int64
	started   bool // the history already holds an assistant turn
}

// WithConversationOwner looks up which account answered this conversation last.
// Only requests of a trusted tenant are looked up. A failed read leaves the
// owner unknown, which a dedicated account treats as somebody else's history.
func (s *GatewayService) WithConversationOwner(ctx context.Context, groupID *int64, parsed *ParsedRequest) context.Context {
	tags := AccountAffinityTagsFromContext(ctx)
	if len(tags) != 1 || parsed == nil {
		return ctx
	}
	owner := &conversationOwner{groupID: derefGroupID(groupID), started: hasAssistantTurn(parsed.MessagesRaw())}
	if uid := ParseMetadataUserID(parsed.MetadataUserID); uid != nil && uid.SessionID != "" && s.cache != nil {
		owner.key = "owner:" + tags[0] + ":" + uid.SessionID
		id, err := s.cache.GetSessionAccountID(ctx, owner.groupID, owner.key)
		if err == nil {
			owner.accountID = id
		} else if !errors.Is(err, ErrStickySessionNotFound) {
			owner.started = true
		}
	}
	return context.WithValue(ctx, conversationOwnerKey{}, owner)
}

// RecordConversationOwner stores the account that answered. An account limited
// to its own sessions never takes a conversation back from another one: a
// parallel request that overflowed has already put foreign turns into it.
func (s *GatewayService) RecordConversationOwner(ctx context.Context, account *Account) error {
	owner, _ := ctx.Value(conversationOwnerKey{}).(*conversationOwner)
	if owner == nil || owner.key == "" || account == nil || s.cache == nil {
		return nil
	}
	if account.ownSessionsOnly() {
		if cache, ok := s.cache.(GatewayStickySessionCompareCache); ok {
			_, err := cache.CompareAndBindSessionAccountID(ctx, owner.groupID, owner.key, account.ID, nil, conversationOwnerTTL)
			return err
		}
	}
	return s.cache.SetSessionAccountID(ctx, owner.groupID, owner.key, account.ID, conversationOwnerTTL)
}

func (a *Account) ownSessionsOnly() bool {
	enabled, _ := a.Extra[AffinityOwnSessionsExtraKey].(bool)
	return enabled && a.IsAffinityReserved()
}

// acceptsConversation reports whether the account may see this request's
// history: always, unless it is limited to conversations it starts or answered
// last. Without knowledge of the history such an account stays out.
func (a *Account) acceptsConversation(ctx context.Context) bool {
	if !a.ownSessionsOnly() {
		return true
	}
	owner, _ := ctx.Value(conversationOwnerKey{}).(*conversationOwner)
	if owner == nil {
		return false
	}
	if owner.accountID > 0 {
		return owner.accountID == a.ID
	}
	return !owner.started
}

func filterAccountsByConversation(ctx context.Context, accounts []Account) []Account {
	return slices.DeleteFunc(slices.Clone(accounts), func(a Account) bool { return !a.acceptsConversation(ctx) })
}

// hasAssistantTurn reports whether an earlier turn was answered. A closing
// assistant message is the caller's own prefill, not an answer.
func hasAssistantTurn(messages []byte) bool {
	found, answered := false, false
	gjson.ParseBytes(messages).ForEach(func(_, message gjson.Result) bool {
		found = answered
		answered = answered || message.Get("role").String() == "assistant"
		return !found
	})
	return found
}
