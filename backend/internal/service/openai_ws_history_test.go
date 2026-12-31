//go:build unit

package service

import (
	"context"
	"crypto/sha256"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// Preserve the original cold parser for differential tests.
func newOpenAIWSUpgradeTurn(req *http.Request, accountID int64, route string) (*openAIWSUpgradeTurn, error) {
	return (*openAIWSUpgrader)(nil).parseUpgradeTurn(req, accountID, route)
}

func wsHistoryRequest(t testing.TB, scope, input string) *http.Request {
	t.Helper()
	req, err := http.NewRequestWithContext(context.WithValue(context.Background(), openAIWSUpgradeScopeKey{}, scope),
		http.MethodPost, "https://example.invalid/v1/responses",
		strings.NewReader(`{"model":"synthetic","prompt_cache_key":"session","input":[`+input+`]}`))
	require.NoError(t, err)
	req.Header.Set("Authorization", "Bearer synthetic")
	return req
}

func wsHistoryFixture(t testing.TB, input string) (*openAIWSUpgrader, *openAIWSUpgradeSession) {
	t.Helper()
	u := &openAIWSUpgrader{}
	turn, err := u.parseUpgradeTurn(wsHistoryRequest(t, "A", input), 11, "proxy")
	require.NoError(t, err)
	require.NotNil(t, turn.prefix)
	now := time.Now()
	s := &openAIWSUpgradeSession{key: turn.key, items: turn.items, options: turn.options, prefix: turn.prefix, accountID: 11, responseID: "r", createdAt: now, lastUsed: now}
	u.sessions = map[string][]*openAIWSUpgradeSession{turn.key: {s}}
	return u, s
}

func TestWSHistoryStrictPrefix(t *testing.T) {
	input := `{"type":"reasoning","encrypted_content":"abc","metadata":{"thing":2}},{"type":"custom_tool_call","call_id":"call_a","namespace":"ns","input":"` + strings.Repeat("x", 1<<17) + `"}`
	u, s := wsHistoryFixture(t, input)
	for _, tt := range []struct {
		edit, replacement, scope string
		skip                     int
	}{
		{"", "", "A", 2},
		{"abc", "def", "A", 0}, {"call_a", "call_b", "A", 0}, {"thing", "thing2", "A", 0},
		{"ns", "other", "A", 0}, {"xxx", "xyx", "A", 0}, {`"type":`, `"type": `, "A", 0},
		{"", "", "B", 0},
	} {
		body := strings.Replace(input, tt.edit, tt.replacement, 1) + `,{"type":"custom_tool_call_output","call_id":"call_a","output":"ok"}`
		req := wsHistoryRequest(t, tt.scope, body)
		fast, err := u.parseUpgradeTurn(req, 11, "proxy")
		require.NoError(t, err)
		cold, err := newOpenAIWSUpgradeTurn(req, 11, "proxy")
		require.NoError(t, err)
		_, skip := u.reuseHistory(fast, make([][sha256.Size]byte, len(fast.input)))
		require.Equal(t, tt.skip, skip)
		require.Equal(t, cold.items, fast.items)
		require.Equal(t, cold.extends(s), fast.extends(s))
		require.Same(t, cold.choose(u.sessions[cold.key]), fast.choose(u.sessions[fast.key]))
		a, ai, err := cold.frame(s)
		require.NoError(t, err)
		b, bi, err := fast.frame(s)
		require.NoError(t, err)
		require.Equal(t, ai, bi)
		require.True(t, slices.Equal(a, b))
	}
	bad, err := u.parseUpgradeTurn(wsHistoryRequest(t, "A", input+",null"), 11, "proxy")
	require.NoError(t, err)
	require.Nil(t, bad.prefix)
	require.Nil(t, bad.items)
	short, err := u.parseUpgradeTurn(wsHistoryRequest(t, "A", `{"type":"message","content":"hi"}`), 11, "proxy")
	require.NoError(t, err)
	require.Nil(t, short.prefix)
	anonymous, err := u.parseUpgradeTurn(wsHistoryRequest(t, "", input), 11, "proxy")
	require.NoError(t, err)
	require.Nil(t, anonymous.prefix)
}

func TestWSHistoryBoundAndIdle(t *testing.T) {
	input := strings.Repeat(`{"type":"message","content":"synthetic"},`, wsHistoryMaxItems) + `{"type":"message","content":"end"}`
	u, s := wsHistoryFixture(t, input)
	require.Len(t, s.prefix.items, wsHistoryMaxItems)
	require.NotSame(t, &s.items[0], &s.prefix.items[0])
	old := *s
	old.lastUsed = s.lastUsed.Add(-time.Second)
	old.prefix = &wsHistoryPrefix{}
	u.sessions[s.key] = append(u.sessions[s.key], &old)
	require.Same(t, s.prefix, u.latestHistory(s.key))
	s.busy = true
	require.Same(t, old.prefix, u.latestHistory(s.key))
	old.responseID = ""
	require.Nil(t, u.latestHistory(s.key))
	s.busy = false
	s.lastUsed = time.Now().Add(-openAIWSUpgradeIdleTTL)
	require.Nil(t, u.latestHistory(s.key))
	s.lastUsed = time.Now()
	s.createdAt = time.Now().Add(-openAIWSUpgradeMaxAge)
	require.Nil(t, u.latestHistory(s.key))
}

func TestWSHistoryConcurrentReaders(t *testing.T) {
	input := `{"type":"message","content":"` + strings.Repeat("x", wsHistoryMinBytes) + `"}`
	u, s := wsHistoryFixture(t, input)
	original := s.prefix
	key := s.key
	done := make(chan struct{})
	go func() {
		defer close(done)
		for range 500 {
			u.mu.Lock()
			s.busy = true
			u.mu.Unlock()
			s.prefix = &wsHistoryPrefix{raw: original.raw, items: slices.Clone(original.items)}
			u.mu.Lock()
			s.busy = false
			u.mu.Unlock()
		}
	}()
	for range 1000 {
		if p := u.latestHistory(key); p != nil && (p.raw != original.raw || !slices.Equal(p.items, original.items)) {
			t.Fatal("mutable prefix")
		}
	}
	<-done
}

func BenchmarkWSHistoryTurn(b *testing.B) {
	input := strings.Repeat(`{"type":"custom_tool_call_output","call_id":"id","output":"`+strings.Repeat("x", 4096)+`"},`, 256) + `{"type":"message","content":"next"}`
	u, _ := wsHistoryFixture(b, input)
	req := wsHistoryRequest(b, "A", input+`,{"type":"message","content":"more"}`)
	for _, tt := range []struct {
		name   string
		parser *openAIWSUpgrader
	}{
		{"original", nil}, {"cold", &openAIWSUpgrader{}}, {"warm", u},
	} {
		b.Run(tt.name, func(b *testing.B) {
			b.SetBytes(req.ContentLength)
			b.ReportAllocs()
			for b.Loop() {
				turn, err := tt.parser.parseUpgradeTurn(req, 11, "proxy")
				if err != nil || len(turn.items) != 258 {
					b.Fatal("bad turn")
				}
			}
		})
	}
}
