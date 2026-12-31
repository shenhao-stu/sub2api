//go:build unit

package service

import (
	"crypto/sha256"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

const historyBranchTail = `{"type":"message","role":"user","content":"next"}`

func historyBranchInput(label string) string {
	return `{"type":"message","role":"user","content":"` + strings.Repeat("x", wsHistoryMinBytes) + `"},{"type":"custom_tool_call","call_id":"x","name":"fixture","input":"` + label + `"}`
}

// Entries are ordered oldest to newest. The latest-only lookup therefore
// misses the first branch when a sibling ran between two of its turns.
func historyBranchPool(t testing.TB, bodies ...string) (*openAIWSUpgrader, []*openAIWSUpgradeSession) {
	t.Helper()
	var all []*openAIWSUpgradeSession
	stamp := time.Now().Add(-time.Duration(len(bodies)) * time.Second)
	for i, body := range bodies {
		_, s := wsHistoryFixture(t, body)
		s.lastUsed = stamp.Add(time.Duration(i) * time.Second)
		s.createdAt = stamp
		s.responseID = "branch_" + string(rune('A'+i))
		all = append(all, s)
	}
	u := &openAIWSUpgrader{sessions: map[string][]*openAIWSUpgradeSession{all[0].key: all}}
	return u, all
}

func checkHistoryBranch(t *testing.T, u *openAIWSUpgrader, req *http.Request, accountID int64, route string, want int) *openAIWSUpgradeTurn {
	t.Helper()
	got, err := u.parseUpgradeTurn(req, accountID, route)
	require.NoError(t, err)
	cold, err := newOpenAIWSUpgradeTurn(req, accountID, route)
	require.NoError(t, err)
	require.Equal(t, want, got.memoItems)
	require.Equal(t, cold.key, got.key)
	require.Equal(t, cold.items, got.items)
	require.Equal(t, cold.options, got.options)
	pool := u.sessions[got.key]
	require.Same(t, cold.choose(pool), got.choose(pool))
	for _, s := range pool {
		require.Equal(t, cold.extends(s), got.extends(s))
		a, ai, err := cold.frame(s)
		require.NoError(t, err)
		b, bi, err := got.frame(s)
		require.NoError(t, err)
		require.Equal(t, ai, bi)
		require.True(t, slices.Equal(a, b))
	}
	return got
}

func TestWSHistoryBranchesLongest(t *testing.T) {
	a, b := historyBranchInput("a"), historyBranchInput("b")
	longer := a + "," + historyBranchTail
	other := b + "," + historyBranchTail
	for _, tc := range []struct {
		name         string
		pool         []string
		body         string
		skip, branch int
	}{
		{"ABA", []string{a, b}, a, 2, 0},
		{"matching_newest", []string{a, b}, b, 2, 1},
		{"shorter_newest", []string{longer, other, a}, longer, 3, 0},
		{"longer_newest", []string{a, other, longer}, longer, 3, 2},
		{"partial_only", []string{a, other}, longer, 2, 0},
		{"longer_than_request", []string{a, longer + "," + historyBranchTail}, a, 2, 0},
		{"all_eight", []string{a, b, b, b, b, b, b, b}, a, 2, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			u, pool := historyBranchPool(t, tc.pool...)
			req := wsHistoryRequest(t, "A", tc.body+","+historyBranchTail)
			got := checkHistoryBranch(t, u, req, 11, "proxy", tc.skip)
			require.Same(t, pool[tc.branch], got.choose(pool))
			require.NotSame(t, &pool[tc.branch].prefix.items[0], &got.items[0])
		})
	}
}

func TestWSHistoryBranchesNoShortcut(t *testing.T) {
	a, b := historyBranchInput("a"), historyBranchInput("b")
	u, pool := historyBranchPool(t, a, b)
	for _, tc := range []struct {
		name, body, scope, route string
		account                  int64
	}{
		{"changed", historyBranchInput("z"), "A", "proxy", 11},
		{"whitespace", strings.Replace(a, `"role":`, `"role": `, 1), "A", "proxy", 11},
		{"other_scope", a, "B", "proxy", 11},
		{"other_proxy", a, "A", "proxy2", 11},
		{"other_account", a, "A", "proxy", 12},
		{"other_key", a, "A", "proxy", 11},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := wsHistoryRequest(t, tc.scope, tc.body+","+historyBranchTail)
			if tc.name == "other_key" {
				req.Header.Set("Authorization", "Bearer second-fixture")
			}
			checkHistoryBranch(t, u, req, tc.account, tc.route, 0)
		})
	}
	// Matching raw data does not bypass an option mismatch or a bad suffix.
	pool[0].options["model"] = sha256.Sum256([]byte("other"))
	got := checkHistoryBranch(t, u, wsHistoryRequest(t, "A", a+","+historyBranchTail), 11, "proxy", 2)
	require.False(t, got.extends(pool[0]))
	bad := checkHistoryBranch(t, u, wsHistoryRequest(t, "A", a+",null"), 11, "proxy", 2)
	require.Nil(t, bad.items)
	require.Nil(t, bad.prefix)
}

func TestWSHistoryBranchesEligibility(t *testing.T) {
	a, b := historyBranchInput("a"), historyBranchInput("b")
	req := wsHistoryRequest(t, "A", a+","+historyBranchTail)
	for name, change := range map[string]func(*openAIWSUpgradeSession){
		"busy":           func(s *openAIWSUpgradeSession) { s.busy = true },
		"probe":          func(s *openAIWSUpgradeSession) { s.probe = make(chan struct{}) },
		"wrong_key":      func(s *openAIWSUpgradeSession) { s.key = "other" },
		"missing_parent": func(s *openAIWSUpgradeSession) { s.responseID = "" },
		"no_memo":        func(s *openAIWSUpgradeSession) { s.prefix = nil },
		"idle":           func(s *openAIWSUpgradeSession) { s.lastUsed = time.Now().Add(-openAIWSUpgradeIdleTTL) },
		"expired":        func(s *openAIWSUpgradeSession) { s.createdAt = time.Now().Add(-openAIWSUpgradeMaxAge) },
	} {
		t.Run(name, func(t *testing.T) {
			u, pool := historyBranchPool(t, a, b)
			change(pool[0])
			checkHistoryBranch(t, u, req, 11, "proxy", 0)
		})
	}
	u, pool := historyBranchPool(t, b, b, b, b, b, b, b, b, a)
	_, count := u.historyCandidates(pool[0].key)
	require.Equal(t, openAIWSUpgradeMaxPerKey, count)
	checkHistoryBranch(t, u, req, 11, "proxy", 0)
}

func TestWSHistoryBranchesConcurrentPublication(t *testing.T) {
	a, b := historyBranchInput("a"), historyBranchInput("b")
	u, pool := historyBranchPool(t, a, b)
	req := wsHistoryRequest(t, "A", a+","+historyBranchTail)
	cold, err := newOpenAIWSUpgradeTurn(req, 11, "proxy")
	require.NoError(t, err)
	s := pool[0]
	original := s.prefix
	start := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		<-start
		for range 1000 {
			u.mu.Lock()
			s.busy = true
			u.mu.Unlock()
			s.prefix = &wsHistoryPrefix{raw: original.raw, items: slices.Clone(original.items)}
			u.mu.Lock()
			s.busy = false
			u.mu.Unlock()
		}
	}()
	close(start)
	defer wg.Wait()
	for range 100 {
		got, err := u.parseUpgradeTurn(req, 11, "proxy")
		require.NoError(t, err)
		require.True(t, got.memoItems == 0 || got.memoItems == 2)
		require.Equal(t, cold.items, got.items)
	}
}

// Use the same current parser and exact same A request for each pool.
// latest_only_miss retains only B, as the original prefix lookup did.
// None of these benchmarks measure inference or provider cache fees.
func BenchmarkWSHistoryInterleaved(b *testing.B) {
	prefix := strings.Repeat(`{"type":"custom_tool_call_output","call_id":"id","output":"`+strings.Repeat("x", 4096)+`"},`, 256)
	a, other := prefix+historyBranchTail, prefix+`{"type":"message","role":"user","content":"else"}`
	both, _ := historyBranchPool(b, a, other)
	latest, _ := historyBranchPool(b, other)
	all, _ := historyBranchPool(b, a, other, other, other, other, other, other, other)
	req := wsHistoryRequest(b, "A", a+","+historyBranchTail)
	for _, tc := range []struct {
		name string
		pool *openAIWSUpgrader
		want int
	}{
		{"latest_only_miss", latest, 0},
		{"two_branches", both, 257},
		{"eight_branches", all, 257},
	} {
		b.Run(tc.name, func(b *testing.B) {
			b.SetBytes(req.ContentLength)
			b.ReportAllocs()
			for b.Loop() {
				turn, err := tc.pool.parseUpgradeTurn(req, 11, "proxy")
				if err != nil || turn.memoItems != tc.want || len(turn.items) != 258 {
					b.Fatal("unexpected memo hit or invalid input")
				}
			}
		})
	}
}
