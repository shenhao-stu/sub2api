package service

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"slices"
	"strings"
	"time"

	"github.com/tidwall/gjson"
)

// conversationOwnerTTL outlives the one-hour sticky binding: a conversation
// picked up again days later still belongs to the account that answered it.
const conversationOwnerTTL = 30 * 24 * time.Hour

// ownConversationWait is how long a conversation queues for its dedicated
// account before a shared one answers. Moving it rewrites its prompt cache, so
// a short wait is the cheaper choice; a long one is not.
const ownConversationWait = 10 * time.Second

type (
	conversationOwnerKey struct{}
	unyieldingKey        struct{}
)

// conversationOwner is what account selection knows about the history a request
// carries. accountID is the account that answered last, 0 when unrecorded.
type conversationOwner struct {
	groupID   int64
	key       string // the record of this conversation
	session   string // the record of its session, kept for shared accounts
	accountID int64
	recorded  int64 // what the conversation's own record says
	written   int64 // what this request has written there
	started   bool  // the history already holds an assistant turn
}

// WithConversationOwner looks up which account answered this conversation last.
// One client session holds many conversations: the main one, its sub-agents, and
// what follows a compaction. Each has its own record. One that already has
// history but no record of its own falls back to the record of its session.
// Only requests of a trusted tenant are looked up. A failed read leaves the
// owner unknown, which a dedicated account treats as somebody else's history.
func (s *GatewayService) WithConversationOwner(ctx context.Context, groupID *int64, parsed *ParsedRequest) context.Context {
	tags := AccountAffinityTagsFromContext(ctx)
	if len(tags) != 1 || parsed == nil {
		return ctx
	}
	owner := &conversationOwner{groupID: derefGroupID(groupID), started: hasAssistantTurn(parsed.MessagesRaw())}
	if uid := ParseMetadataUserID(parsed.MetadataUserID); uid != nil && uid.SessionID != "" && s.cache != nil {
		owner.session = "owner:" + tags[0] + ":" + uid.SessionID
		owner.key = owner.session + ":" + conversationOpening(parsed.MessagesRaw())
		id, err := s.cache.GetSessionAccountID(ctx, owner.groupID, owner.key)
		if err == nil {
			owner.recorded = id
		}
		if owner.started && errors.Is(err, ErrStickySessionNotFound) {
			id, err = s.cache.GetSessionAccountID(ctx, owner.groupID, owner.session)
		}
		if err == nil {
			owner.accountID = id
		} else if !errors.Is(err, ErrStickySessionNotFound) {
			owner.started = true
		}
	}
	return context.WithValue(ctx, conversationOwnerKey{}, owner)
}

// ClaimConversation notes the account that is about to answer. It runs before
// the request is sent: a client can break an answer off and carry half of it
// into the next turn while the gateway is still reading the rest.
func (s *GatewayService) ClaimConversation(ctx context.Context, account *Account) error {
	owner, _ := ctx.Value(conversationOwnerKey{}).(*conversationOwner)
	if owner == nil || account == nil || owner.recorded == account.ID {
		return nil
	}
	return s.RecordConversationOwner(ctx, account)
}

// RecordConversationOwner stores the account that answered, unless this request
// has done so already. An account limited to its own sessions never takes a
// conversation back from another one: a parallel request that overflowed has
// already put foreign turns into it. Nor does it vouch for the whole session,
// whose other conversations it may never have seen.
func (s *GatewayService) RecordConversationOwner(ctx context.Context, account *Account) error {
	owner, _ := ctx.Value(conversationOwnerKey{}).(*conversationOwner)
	if owner == nil || owner.key == "" || account == nil || s.cache == nil || owner.written == account.ID {
		return nil
	}
	var err error
	if cache, ok := s.cache.(GatewayStickySessionCompareCache); ok && account.ownSessionsOnly() {
		_, err = cache.CompareAndBindSessionAccountID(ctx, owner.groupID, owner.key, account.ID, nil, conversationOwnerTTL)
	} else {
		err = errors.Join(
			s.cache.SetSessionAccountID(ctx, owner.groupID, owner.key, account.ID, conversationOwnerTTL),
			s.cache.SetSessionAccountID(ctx, owner.groupID, owner.session, account.ID, conversationOwnerTTL))
	}
	if err == nil {
		owner.written = account.ID
	}
	return err
}

// OwnSessionsOnly reports whether the account is limited to conversations it
// starts or answered last.
func (a *Account) OwnSessionsOnly() bool { return a.ownSessionsOnly() }

func (a *Account) ownSessionsOnly() bool {
	enabled, _ := a.Extra[AffinityOwnSessionsExtraKey].(bool)
	return enabled && a.IsAffinityReserved()
}

// acceptsConversation reports whether the account may see this request's
// history: always, unless it is limited to conversations it starts or answered
// last. Without knowledge of the history such an account stays out. A request
// without an earlier answer has no history, whoever answered the same words
// before: clients repeat helper requests with one opening all session long.
func (a *Account) acceptsConversation(ctx context.Context) bool {
	if !a.ownSessionsOnly() {
		return true
	}
	owner, _ := ctx.Value(conversationOwnerKey{}).(*conversationOwner)
	if owner == nil {
		return false
	}
	return !owner.started || owner.accountID == a.ID
}

// dedicatedAccount returns the account limited to its own conversations that may
// take this one. The accounts have already been filtered by acceptsConversation.
func dedicatedAccount(accounts []Account) *Account {
	for i := range accounts {
		if accounts[i].ownSessionsOnly() {
			return &accounts[i]
		}
	}
	return nil
}

// dedicatedAccountServes applies the checks a bound account has to pass.
func (s *GatewayService) dedicatedAccountServes(ctx context.Context, account *Account, platform string, useMixed bool, model string) bool {
	return !shouldClearStickySession(account, model) &&
		s.isAccountSchedulableForSelection(account) &&
		s.gatewaySchedulingPlatformMatchesAccount(ctx, account, platform, useMixed) &&
		s.isGatewayAccountProfitEligible(ctx, account) &&
		s.gatewaySchedulingModelSupported(ctx, account, model) &&
		s.isAccountSchedulableForModelSelection(ctx, account, model) &&
		s.isAccountSchedulableForQuota(account) &&
		s.isAccountSchedulableForWindowCost(ctx, account, true) &&
		s.isAccountSchedulableForRPM(ctx, account, true)
}

// ConversationStarted reports whether the request carries earlier answers.
func ConversationStarted(ctx context.Context) bool {
	owner, _ := ctx.Value(conversationOwnerKey{}).(*conversationOwner)
	return owner == nil || owner.started
}

// WithoutYielding makes a request stay in the queue of its dedicated account,
// once it has found every other account taken.
func WithoutYielding(ctx context.Context) context.Context {
	return context.WithValue(ctx, unyieldingKey{}, true)
}

func yieldsToOthers(ctx context.Context) bool { return ctx.Value(unyieldingKey{}) == nil }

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

// conversationOpening identifies a conversation inside its session by the first
// words of the user. The reminders a client puts around them change between
// turns and are left out. Conversations that open without words share one name.
func conversationOpening(messages []byte) string {
	opening := ""
	gjson.ParseBytes(messages).ForEach(func(_, message gjson.Result) bool {
		if message.Get("role").String() != "user" {
			return true
		}
		content := message.Get("content")
		if !content.IsArray() {
			opening = withoutSystemReminders(content.String())
			return false
		}
		content.ForEach(func(_, block gjson.Result) bool {
			if block.Get("type").String() == "text" {
				opening = withoutSystemReminders(block.Get("text").String())
			}
			return opening == ""
		})
		return false
	})
	if opening == "" {
		return "-"
	}
	sum := sha256.Sum256([]byte(opening))
	return hex.EncodeToString(sum[:12])
}

func withoutSystemReminders(text string) string {
	var kept strings.Builder
	for {
		before, rest, found := strings.Cut(text, "<system-reminder>")
		_, after, closed := strings.Cut(rest, "</system-reminder>")
		if !found || !closed {
			_, _ = kept.WriteString(text)
			return strings.Join(strings.Fields(kept.String()), " ")
		}
		_, _ = kept.WriteString(before)
		_, _ = kept.WriteString(" ")
		text = after
	}
}
