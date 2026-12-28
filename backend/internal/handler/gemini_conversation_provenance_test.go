//go:build unit

package handler

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/pkg/antigravity"
	"github.com/Wei-Shaw/sub2api/internal/pkg/logger"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/sjson"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"
)

const (
	// The group and default API key serveAntigravityGeminiModelsWith sets up.
	geminiProvenanceTestGroupID  = int64(88)
	geminiProvenanceTestAPIKeyID = int64(7)
	geminiProvenanceTestModel    = "gemini-3.1-pro-preview"
	geminiProvenanceTestConvID   = "conv-abc123"

	geminiProvenanceKeyPrefix = "gemini:conv:"
)

// geminiProvenanceSignatureBody is a tool-call history in which every part the
// upstream signs carries its signature, as a client replays it on the next turn.
// The forwarder therefore adds no placeholder of its own, and a placeholder in
// the forwarded body can only come from the cleanup under test.
const geminiProvenanceSignatureBody = `{"contents":[
	{"role":"user","parts":[{"text":"hi"}]},
	{"role":"model","parts":[
		{"text":"reasoning","thought":true,"thoughtSignature":"real-sig-abc"},
		{"functionCall":{"id":"toolu_1","name":"read_file","args":{"path":"a.go"}},"thoughtSignature":"real-sig-def"}
	]},
	{"role":"user","parts":[{"functionResponse":{"id":"toolu_1","name":"read_file","response":{"ok":true}}}]}
]}`

var geminiProvenanceRealSignatures = []string{`"thoughtSignature":"real-sig-abc"`, `"thoughtSignature":"real-sig-def"`}

// wantGeminiConversationProvenanceKey restates the key format independently of
// the production code, so these tests pin it instead of echoing it.
func wantGeminiConversationProvenanceKey(apiKeyID int64, conversationID string) string {
	sum := sha256.Sum256([]byte(fmt.Sprintf("%d:%s", apiKeyID, conversationID)))
	return geminiProvenanceKeyPrefix + hex.EncodeToString(sum[:])[:32]
}

// geminiSignatureBodyWithConversation adds a top-level conversationId, given as
// raw JSON, to the signed tool-call history.
func geminiSignatureBodyWithConversation(t *testing.T, rawConversationID string) string {
	t.Helper()
	body, err := sjson.SetRaw(geminiProvenanceSignatureBody, "conversationId", rawConversationID)
	require.NoError(t, err)
	return body
}

type geminiProvenanceCacheWrite struct {
	groupID  int64
	session  string
	account  int64
	ttl      time.Duration
	ctxErr   error
	deadline time.Time
}

// geminiProvenanceCache is a keyed sticky cache. stickyWritebackCache holds one
// value for every key, which cannot tell the conversation record apart from the
// request's own sticky session binding.
type geminiProvenanceCache struct {
	service.GatewayCache
	mu       sync.Mutex
	bindings map[string]int64
	getErr   map[string]error
	setErr   map[string]error
	lookups  []string
	writes   []geminiProvenanceCacheWrite
	// beforeWrite runs inside a write, before its context is inspected.
	beforeWrite func(session string)
}

func newGeminiProvenanceCache() *geminiProvenanceCache {
	return &geminiProvenanceCache{bindings: map[string]int64{}, getErr: map[string]error{}, setErr: map[string]error{}}
}

func geminiProvenanceCacheKey(groupID int64, session string) string {
	return fmt.Sprintf("%d:%s", groupID, session)
}

func (c *geminiProvenanceCache) seed(session string, accountID int64) {
	c.bindings[geminiProvenanceCacheKey(geminiProvenanceTestGroupID, session)] = accountID
}

func (c *geminiProvenanceCache) bound(session string) (int64, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	accountID, ok := c.bindings[geminiProvenanceCacheKey(geminiProvenanceTestGroupID, session)]
	return accountID, ok
}

func (c *geminiProvenanceCache) GetSessionAccountID(_ context.Context, groupID int64, session string) (int64, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.lookups = append(c.lookups, session)
	if err := c.getErr[session]; err != nil {
		return 0, err
	}
	accountID, ok := c.bindings[geminiProvenanceCacheKey(groupID, session)]
	if !ok {
		return 0, service.ErrStickySessionNotFound
	}
	return accountID, nil
}

func (c *geminiProvenanceCache) SetSessionAccountID(ctx context.Context, groupID int64, session string, accountID int64, ttl time.Duration) error {
	if c.beforeWrite != nil {
		c.beforeWrite(session)
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	deadline, _ := ctx.Deadline()
	c.writes = append(c.writes, geminiProvenanceCacheWrite{
		groupID: groupID, session: session, account: accountID, ttl: ttl, ctxErr: ctx.Err(), deadline: deadline,
	})
	if err := c.setErr[session]; err != nil {
		return err
	}
	c.bindings[geminiProvenanceCacheKey(groupID, session)] = accountID
	return nil
}

func (c *geminiProvenanceCache) RefreshSessionTTL(context.Context, int64, string, time.Duration) error {
	return nil
}

func (c *geminiProvenanceCache) DeleteSessionAccountID(_ context.Context, groupID int64, session string) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	delete(c.bindings, geminiProvenanceCacheKey(groupID, session))
	return nil
}

// lookupsWhere and writesWhere split the cache traffic of a request into its
// conversation records (provenance) and its own sticky session accesses.
func (c *geminiProvenanceCache) lookupsWhere(provenance bool) []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	var out []string
	for _, session := range c.lookups {
		if strings.HasPrefix(session, geminiProvenanceKeyPrefix) == provenance {
			out = append(out, session)
		}
	}
	return out
}

func (c *geminiProvenanceCache) writesWhere(provenance bool) []geminiProvenanceCacheWrite {
	c.mu.Lock()
	defer c.mu.Unlock()
	var out []geminiProvenanceCacheWrite
	for _, write := range c.writes {
		if strings.HasPrefix(write.session, geminiProvenanceKeyPrefix) == provenance {
			out = append(out, write)
		}
	}
	return out
}

func (c *geminiProvenanceCache) provenanceLookups() []string { return c.lookupsWhere(true) }
func (c *geminiProvenanceCache) stickyLookups() []string     { return c.lookupsWhere(false) }
func (c *geminiProvenanceCache) provenanceWrites() []geminiProvenanceCacheWrite {
	return c.writesWhere(true)
}
func (c *geminiProvenanceCache) stickyWrites() []geminiProvenanceCacheWrite {
	return c.writesWhere(false)
}

type geminiProvenanceRun struct {
	accounts []*service.Account
	upstream *geminiSignatureCaptureUpstream
	cache    *geminiProvenanceCache
	body     string
	apiKeyID int64
	action   string
	// cancelRequestOnProvenanceWrite cancels the request context while the
	// conversation record is being written.
	cancelRequestOnProvenanceWrite bool
}

type geminiProvenanceResult struct {
	status int
	body   string
	logs   *observer.ObservedLogs
}

func (r geminiProvenanceRun) serve(t *testing.T) geminiProvenanceResult {
	t.Helper()
	core, logs := observer.New(zap.InfoLevel)
	var cancelRequest context.CancelFunc
	if r.cancelRequestOnProvenanceWrite {
		r.cache.beforeWrite = func(session string) {
			if strings.HasPrefix(session, geminiProvenanceKeyPrefix) && cancelRequest != nil {
				cancelRequest()
			}
		}
	}
	rec := serveAntigravityGeminiModelsWith(t, r.accounts, r.upstream, geminiProvenanceTestModel, r.body, antigravityGeminiModelsOptions{
		cache:    r.cache,
		apiKeyID: r.apiKeyID,
		action:   r.action,
		wrapContext: func(ctx context.Context) context.Context {
			ctx, cancelRequest = context.WithCancel(logger.IntoContext(ctx, zap.New(core)))
			t.Cleanup(cancelRequest)
			return ctx
		},
	})
	return geminiProvenanceResult{status: rec.Code, body: rec.Body.String(), logs: logs}
}

func (r geminiProvenanceResult) logged(message string) []observer.LoggedEntry {
	return r.logs.FilterMessage(message).All()
}

func loggedInt64(t *testing.T, entry observer.LoggedEntry, key string) int64 {
	t.Helper()
	for _, field := range entry.Context {
		if field.Key == key {
			return field.Integer
		}
	}
	t.Fatalf("log %q has no field %q", entry.Message, key)
	return 0
}

func requireSignatureKept(t *testing.T, sent string) {
	t.Helper()
	for _, signature := range geminiProvenanceRealSignatures {
		require.Contains(t, sent, signature)
	}
	require.NotContains(t, sent, antigravity.DummyThoughtSignature)
}

func requireSignatureReplaced(t *testing.T, sent string) {
	t.Helper()
	require.Contains(t, sent, antigravity.DummyThoughtSignature)
	for _, signature := range geminiProvenanceRealSignatures {
		require.NotContains(t, sent, signature)
	}
}

func geminiForbiddenResponse() *http.Response {
	return &http.Response{
		StatusCode: http.StatusForbidden,
		Header:     http.Header{"Content-Type": []string{"application/json"}},
		Body:       io.NopCloser(strings.NewReader(`{"error":{"code":403,"message":"forbidden","status":"PERMISSION_DENIED"}}`)),
	}
}

func TestGeminiV1BetaModels_ConversationProvenance(t *testing.T) {
	key := wantGeminiConversationProvenanceKey(geminiProvenanceTestAPIKeyID, geminiProvenanceTestConvID)
	conversationBody := geminiSignatureBodyWithConversation(t, `"`+geminiProvenanceTestConvID+`"`)

	t.Run("recorded account is the selected account keeps signature", func(t *testing.T) {
		cache := newGeminiProvenanceCache()
		cache.seed(key, 202)
		upstream := &geminiSignatureCaptureUpstream{}
		res := geminiProvenanceRun{
			accounts: []*service.Account{newAntigravityTestAccount(202, 1, nil)},
			upstream: upstream, cache: cache, body: conversationBody,
		}.serve(t)

		require.Equal(t, http.StatusOK, res.status, res.body)
		require.Equal(t, []int64{202}, upstream.accountIDs)
		requireSignatureKept(t, upstream.bodies[0])
		require.Equal(t, []string{key}, cache.provenanceLookups(), "the record is read once, by its own key")

		matched := res.logged("gemini.conversation_provenance_matched")
		require.Len(t, matched, 1)
		require.Equal(t, int64(202), loggedInt64(t, matched[0], "account_id"))
		require.Empty(t, res.logged("gemini.sticky_session_binding_missing"))
	})

	t.Run("recorded account is another account replaces signature", func(t *testing.T) {
		cache := newGeminiProvenanceCache()
		// The record names the lower priority account; selection must not follow it.
		cache.seed(key, 212)
		upstream := &geminiSignatureCaptureUpstream{}
		res := geminiProvenanceRun{
			accounts: []*service.Account{newAntigravityTestAccount(211, 1, nil), newAntigravityTestAccount(212, 2, nil)},
			upstream: upstream, cache: cache, body: conversationBody,
		}.serve(t)

		require.Equal(t, http.StatusOK, res.status, res.body)
		require.Equal(t, []int64{211}, upstream.accountIDs, "the record must not steer account selection")
		requireSignatureReplaced(t, upstream.bodies[0])
		require.Len(t, res.logged("gemini.sticky_session_binding_missing"), 1)
		require.Empty(t, res.logged("gemini.conversation_provenance_matched"))
	})

	t.Run("no record replaces signature", func(t *testing.T) {
		cache := newGeminiProvenanceCache()
		upstream := &geminiSignatureCaptureUpstream{}
		res := geminiProvenanceRun{
			accounts: []*service.Account{newAntigravityTestAccount(202, 1, nil)},
			upstream: upstream, cache: cache, body: conversationBody,
		}.serve(t)

		require.Equal(t, http.StatusOK, res.status, res.body)
		requireSignatureReplaced(t, upstream.bodies[0])
		require.Len(t, res.logged("gemini.sticky_session_binding_missing"), 1)
		require.Empty(t, res.logged("gemini.conversation_provenance_matched"))
	})

	t.Run("failed lookup replaces signature", func(t *testing.T) {
		cache := newGeminiProvenanceCache()
		cache.seed(key, 202)
		cache.getErr[key] = errors.New("cache unavailable")
		upstream := &geminiSignatureCaptureUpstream{}
		res := geminiProvenanceRun{
			accounts: []*service.Account{newAntigravityTestAccount(202, 1, nil)},
			upstream: upstream, cache: cache, body: conversationBody,
		}.serve(t)

		require.Equal(t, http.StatusOK, res.status, res.body)
		requireSignatureReplaced(t, upstream.bodies[0])
		require.Len(t, res.logged("gemini.sticky_session_binding_missing"), 1)
		require.Empty(t, res.logged("gemini.conversation_provenance_matched"))
	})

	t.Run("unusable conversation id replaces signature", func(t *testing.T) {
		overlong := strings.Repeat("c", 257)
		for _, tt := range []struct {
			name string
			body string
			// decoys are the values a looser reading of the body would hash.
			decoys []string
		}{
			{name: "absent", body: geminiProvenanceSignatureBody, decoys: []string{""}},
			{name: "empty", body: geminiSignatureBodyWithConversation(t, `""`), decoys: []string{""}},
			{name: "blank", body: geminiSignatureBodyWithConversation(t, `"  \t\n "`), decoys: []string{"", "  \t\n "}},
			{name: "overlong", body: geminiSignatureBodyWithConversation(t, `"`+overlong+`"`), decoys: []string{overlong, overlong[:256]}},
			{name: "number", body: geminiSignatureBodyWithConversation(t, `12345`), decoys: []string{"12345"}},
			{name: "boolean", body: geminiSignatureBodyWithConversation(t, `true`), decoys: []string{"true"}},
			{name: "object", body: geminiSignatureBodyWithConversation(t, `{"id":"`+geminiProvenanceTestConvID+`"}`), decoys: []string{geminiProvenanceTestConvID}},
			{
				name: "nested below the top level",
				body: func() string {
					body, err := sjson.Set(geminiProvenanceSignatureBody, "generationConfig.conversationId", geminiProvenanceTestConvID)
					require.NoError(t, err)
					return body
				}(),
				decoys: []string{geminiProvenanceTestConvID},
			},
		} {
			t.Run(tt.name, func(t *testing.T) {
				cache := newGeminiProvenanceCache()
				for _, decoy := range tt.decoys {
					cache.seed(wantGeminiConversationProvenanceKey(geminiProvenanceTestAPIKeyID, decoy), 202)
				}
				upstream := &geminiSignatureCaptureUpstream{}
				res := geminiProvenanceRun{
					accounts: []*service.Account{newAntigravityTestAccount(202, 1, nil)},
					upstream: upstream, cache: cache, body: tt.body,
				}.serve(t)

				require.Equal(t, http.StatusOK, res.status, res.body)
				requireSignatureReplaced(t, upstream.bodies[0])
				require.Len(t, res.logged("gemini.sticky_session_binding_missing"), 1)
				require.Empty(t, cache.provenanceLookups(), "nothing is looked up without a usable conversation id")
				require.Empty(t, cache.provenanceWrites(), "nothing is recorded without a usable conversation id")
			})
		}
	})

	t.Run("success records the serving account", func(t *testing.T) {
		cache := newGeminiProvenanceCache()
		upstream := &geminiSignatureCaptureUpstream{}
		started := time.Now()
		res := geminiProvenanceRun{
			accounts: []*service.Account{newAntigravityTestAccount(202, 1, nil)},
			upstream: upstream, cache: cache, body: conversationBody,
			cancelRequestOnProvenanceWrite: true,
		}.serve(t)

		require.Equal(t, http.StatusOK, res.status, res.body)
		recorded, ok := cache.bound(key)
		require.True(t, ok, "a served conversation leaves a record")
		require.Equal(t, int64(202), recorded)

		writes := cache.provenanceWrites()
		require.Len(t, writes, 1)
		require.Equal(t, geminiProvenanceTestGroupID, writes[0].groupID)
		require.NoError(t, writes[0].ctxErr, "the write must outlive a request that is canceled meanwhile")
		require.False(t, writes[0].deadline.IsZero(), "the write is bounded by its own timeout")
		require.LessOrEqual(t, writes[0].deadline.Sub(started), 10*time.Second)

		stickyWrites := cache.stickyWrites()
		require.NotEmpty(t, stickyWrites, "the request also binds its sticky session")
		require.Equal(t, stickyWrites[0].ttl, writes[0].ttl, "the record expires like a sticky session")
	})

	t.Run("success without signatures still records and skips the lookup", func(t *testing.T) {
		cache := newGeminiProvenanceCache()
		upstream := &geminiSignatureCaptureUpstream{}
		body := `{"conversationId":"` + geminiProvenanceTestConvID + `","contents":[{"role":"user","parts":[{"text":"hi"}]}]}`
		res := geminiProvenanceRun{
			accounts: []*service.Account{newAntigravityTestAccount(202, 1, nil)},
			upstream: upstream, cache: cache, body: body,
		}.serve(t)

		require.Equal(t, http.StatusOK, res.status, res.body)
		require.Empty(t, cache.provenanceLookups(), "a request without signatures has nothing to decide")
		recorded, ok := cache.bound(key)
		require.True(t, ok)
		require.Equal(t, int64(202), recorded)
	})

	t.Run("failed forward records nothing", func(t *testing.T) {
		cache := newGeminiProvenanceCache()
		cache.seed(key, 299)
		upstream := &geminiSignatureCaptureUpstream{responses: []*http.Response{geminiForbiddenResponse()}}
		res := geminiProvenanceRun{
			accounts: []*service.Account{newAntigravityTestAccount(202, 1, nil)},
			upstream: upstream, cache: cache, body: conversationBody,
		}.serve(t)

		require.GreaterOrEqual(t, res.status, http.StatusBadRequest, res.body)
		require.Equal(t, []int64{202}, upstream.accountIDs)
		require.Empty(t, cache.provenanceWrites())
		recorded, _ := cache.bound(key)
		require.Equal(t, int64(299), recorded, "an account that served nothing does not replace the record")
	})

	// countTokens is answered without the upstream producing any content, so the
	// account it lands on says nothing about where the signatures came from.
	t.Run("countTokens records nothing", func(t *testing.T) {
		cache := newGeminiProvenanceCache()
		cache.seed(key, 299)
		upstream := &geminiSignatureCaptureUpstream{}
		res := geminiProvenanceRun{
			accounts: []*service.Account{newAntigravityTestAccount(202, 1, nil)},
			upstream: upstream, cache: cache, body: conversationBody, action: "countTokens",
		}.serve(t)

		require.Equal(t, http.StatusOK, res.status, res.body)
		require.Empty(t, cache.provenanceWrites())
		recorded, _ := cache.bound(key)
		require.Equal(t, int64(299), recorded)
	})

	t.Run("failed record write does not fail the request", func(t *testing.T) {
		cache := newGeminiProvenanceCache()
		cache.setErr[key] = errors.New("cache unavailable")
		upstream := &geminiSignatureCaptureUpstream{}
		res := geminiProvenanceRun{
			accounts: []*service.Account{newAntigravityTestAccount(202, 1, nil)},
			upstream: upstream, cache: cache, body: conversationBody,
		}.serve(t)

		require.Equal(t, http.StatusOK, res.status, res.body)
		require.Len(t, cache.provenanceWrites(), 1)
		_, ok := cache.bound(key)
		require.False(t, ok)
		warned := res.logged("gemini.conversation_provenance_save_failed")
		require.Len(t, warned, 1)
		require.Equal(t, zap.WarnLevel, warned[0].Level)
		require.Equal(t, int64(202), loggedInt64(t, warned[0], "account_id"))
	})

	t.Run("failover after a match replaces signature on the next account", func(t *testing.T) {
		cache := newGeminiProvenanceCache()
		cache.seed(key, 401)
		upstream := &geminiSignatureCaptureUpstream{responses: []*http.Response{geminiForbiddenResponse()}}
		res := geminiProvenanceRun{
			accounts: []*service.Account{newAntigravityTestAccount(401, 1, nil), newAntigravityTestAccount(402, 2, nil)},
			upstream: upstream, cache: cache, body: conversationBody,
		}.serve(t)

		require.Equal(t, http.StatusOK, res.status, res.body)
		require.Equal(t, []int64{401, 402}, upstream.accountIDs)
		requireSignatureKept(t, upstream.bodies[0])
		requireSignatureReplaced(t, upstream.bodies[1])

		require.Len(t, res.logged("gemini.conversation_provenance_matched"), 1)
		switched := res.logged("gemini.sticky_session_account_switched")
		require.Len(t, switched, 1)
		require.Equal(t, int64(401), loggedInt64(t, switched[0], "from_account_id"))
		require.Equal(t, int64(402), loggedInt64(t, switched[0], "to_account_id"))
		require.Empty(t, res.logged("gemini.sticky_session_binding_missing"))

		require.Equal(t, []string{key}, cache.provenanceLookups(), "the record is not read again after the switch")
		recorded, _ := cache.bound(key)
		require.Equal(t, int64(402), recorded, "the record follows the account that finally served")
	})

	t.Run("another api key does not match", func(t *testing.T) {
		const otherAPIKeyID = int64(8)
		otherKey := wantGeminiConversationProvenanceKey(otherAPIKeyID, geminiProvenanceTestConvID)
		require.NotEqual(t, key, otherKey)

		cache := newGeminiProvenanceCache()
		cache.seed(key, 202)
		upstream := &geminiSignatureCaptureUpstream{}
		res := geminiProvenanceRun{
			accounts: []*service.Account{newAntigravityTestAccount(202, 1, nil)},
			upstream: upstream, cache: cache, body: conversationBody, apiKeyID: otherAPIKeyID,
		}.serve(t)

		require.Equal(t, http.StatusOK, res.status, res.body)
		requireSignatureReplaced(t, upstream.bodies[0])
		require.Equal(t, []string{otherKey}, cache.provenanceLookups())
		require.Empty(t, res.logged("gemini.conversation_provenance_matched"))

		recorded, ok := cache.bound(otherKey)
		require.True(t, ok, "each api key keeps its own record")
		require.Equal(t, int64(202), recorded)
	})

	t.Run("sticky session traffic is unchanged by a match", func(t *testing.T) {
		serve := func(seedRecord bool) *geminiProvenanceCache {
			cache := newGeminiProvenanceCache()
			if seedRecord {
				cache.seed(key, 202)
			}
			res := geminiProvenanceRun{
				accounts: []*service.Account{newAntigravityTestAccount(202, 1, nil)},
				upstream: &geminiSignatureCaptureUpstream{}, cache: cache, body: conversationBody,
			}.serve(t)
			require.Equal(t, http.StatusOK, res.status, res.body)
			return cache
		}
		stickySets := func(cache *geminiProvenanceCache) []string {
			var out []string
			for _, write := range cache.stickyWrites() {
				out = append(out, fmt.Sprintf("%s=%d", write.session, write.account))
			}
			return out
		}

		matched, unmatched := serve(true), serve(false)
		require.NotEmpty(t, unmatched.stickyLookups())
		require.Equal(t, unmatched.stickyLookups(), matched.stickyLookups())
		require.Equal(t, stickySets(unmatched), stickySets(matched))
	})
}

func TestGeminiConversationProvenanceKey(t *testing.T) {
	const apiKeyID = geminiProvenanceTestAPIKeyID
	want := wantGeminiConversationProvenanceKey(apiKeyID, geminiProvenanceTestConvID)
	exactly256 := strings.Repeat("c", 256)

	t.Run("format", func(t *testing.T) {
		// sha256("7:conv-abc123") and sha256("8:conv-abc123"), first 32 hex digits.
		require.Equal(t, "gemini:conv:80eb770d36c4bd4626b2659693552419",
			geminiConversationProvenanceKey(7, []byte(`{"conversationId":"conv-abc123"}`)))
		require.Equal(t, "gemini:conv:20db5f5271005bedb179188fe2a80cff",
			geminiConversationProvenanceKey(8, []byte(`{"conversationId":"conv-abc123"}`)))
	})

	for _, tt := range []struct {
		name string
		body string
		want string
	}{
		{name: "empty body", body: ``},
		{name: "blank body", body: " \n\t "},
		{name: "not json", body: `conversationId=conv-abc123`},
		{name: "json after leading garbage", body: `xx{"conversationId":"conv-abc123"}`},
		{name: "json string root", body: `"conversationId"`},
		{name: "array root", body: `[{"conversationId":"conv-abc123"}]`},
		{name: "absent", body: `{"contents":[]}`},
		{name: "null", body: `{"conversationId":null}`},
		{name: "number", body: `{"conversationId":12345}`},
		{name: "boolean", body: `{"conversationId":true}`},
		{name: "object", body: `{"conversationId":{"id":"conv-abc123"}}`},
		{name: "array", body: `{"conversationId":["conv-abc123"]}`},
		{name: "empty string", body: `{"conversationId":""}`},
		{name: "blank string", body: `{"conversationId":" \t\n "}`},
		{name: "nested in an object", body: `{"generationConfig":{"conversationId":"conv-abc123"}}`},
		{name: "nested in contents", body: `{"contents":[{"conversationId":"conv-abc123","parts":[{"text":"conversationId"}]}]}`},
		{name: "quoted inside a text part", body: `{"contents":[{"parts":[{"text":"{\"conversationId\":\"conv-abc123\"}"}]}]}`},
		{name: "other key spelling", body: `{"conversationid":"conv-abc123","conversation_id":"conv-abc123","ConversationId":"conv-abc123"}`},
		{name: "257 characters", body: `{"conversationId":"` + exactly256 + `c"}`},
		{name: "over the limit in bytes", body: `{"conversationId":"` + strings.Repeat("会", 86) + `"}`},

		{name: "top level", body: `{"conversationId":"conv-abc123"}`, want: want},
		{name: "leading whitespace before the object", body: " \r\n\t" + `{"conversationId":"conv-abc123"}`, want: want},
		{name: "after the contents", body: `{"contents":[{"role":"user","parts":[{"text":"hi"}]}],"conversationId":"conv-abc123"}`, want: want},
		{name: "after a nested namesake", body: `{"generationConfig":{"conversationId":"other"},"conversationId":"conv-abc123"}`, want: want},
		{name: "surrounding whitespace is trimmed", body: `{"conversationId":"  conv-abc123\n"}`, want: want},
		{name: "escaped characters are decoded", body: `{"conversationId":"conv\u002dabc123"}`, want: want},
		{name: "256 characters", body: `{"conversationId":"` + exactly256 + `"}`, want: wantGeminiConversationProvenanceKey(apiKeyID, exactly256)},
		{name: "256 characters after trimming", body: `{"conversationId":" ` + exactly256 + ` "}`, want: wantGeminiConversationProvenanceKey(apiKeyID, exactly256)},
		{name: "single character", body: `{"conversationId":"c"}`, want: wantGeminiConversationProvenanceKey(apiKeyID, "c")},
	} {
		t.Run(tt.name, func(t *testing.T) {
			require.Equal(t, tt.want, geminiConversationProvenanceKey(apiKeyID, []byte(tt.body)))
		})
	}

	t.Run("nil body", func(t *testing.T) {
		require.Empty(t, geminiConversationProvenanceKey(apiKeyID, nil))
	})

	t.Run("api keys do not share a key", func(t *testing.T) {
		body := []byte(`{"conversationId":"conv-abc123"}`)
		first, second := geminiConversationProvenanceKey(7, body), geminiConversationProvenanceKey(8, body)
		require.NotEmpty(t, first)
		require.NotEmpty(t, second)
		require.NotEqual(t, first, second)
		require.Equal(t, first, geminiConversationProvenanceKey(7, body), "the key is stable for one api key")
		// The api key id and the conversation id cannot be traded against each other.
		require.NotEqual(t,
			geminiConversationProvenanceKey(1, []byte(`{"conversationId":"2:x"}`)),
			geminiConversationProvenanceKey(12, []byte(`{"conversationId":":x"}`)))
	})

	t.Run("shape", func(t *testing.T) {
		got := geminiConversationProvenanceKey(apiKeyID, []byte(`{"conversationId":"conv-abc123"}`))
		require.Regexp(t, `^gemini:conv:[0-9a-f]{32}$`, got)
	})
}

func TestGeminiActionProducesThoughtSignatures(t *testing.T) {
	for action, want := range map[string]bool{
		"generateContent":       true,
		"streamGenerateContent": true,
		"countTokens":           false,
		"embedContent":          false,
		"GenerateContent":       false,
		"":                      false,
	} {
		require.Equal(t, want, geminiActionProducesThoughtSignatures(action), action)
	}
}
