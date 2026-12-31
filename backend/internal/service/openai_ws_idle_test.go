package service

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

type wsToolIdleConn struct {
	openAIWSClientConn
	probe  func(context.Context) error
	closed int
}

func (c *wsToolIdleConn) Ping(ctx context.Context) error { return c.probe(ctx) }
func (c *wsToolIdleConn) Close() error                   { c.closed++; return nil }
func wsIdleFixture(probe func(context.Context) error) (*openAIWSUpgrader, *openAIWSUpgradeSession, *wsToolIdleConn) {
	u := &openAIWSUpgrader{}
	conn := &wsToolIdleConn{probe: probe}
	s := &openAIWSUpgradeSession{accountID: 7, warm: true, conn: conn, createdAt: time.Now().Add(-2 * time.Minute), lastUsed: time.Now().Add(-wsToolPingEvery), stop: func() {}, responseID: "parent"}
	u.store(s, "test")
	return u, s, conn
}

func TestOpenAIWSUpgradeIdleEligibility(t *testing.T) {
	newBody := func() *openAIWSUpgradeBody {
		return &openAIWSUpgradeBody{direct: true, shape: wsTurnShape{calls: 1}, turn: &openAIWSUpgradeTurn{fields: map[string]json.RawMessage{"model": json.RawMessage(`"gpt-6.3-astra"`)}}, sess: &openAIWSUpgradeSession{key: "k", responseID: "resp", prefix: &wsHistoryPrefix{}}}
	}
	final := []byte(`{"response":{"status":"completed","usage":{"input_tokens":128000}}}`)
	require.True(t, newBody().keepToolTransport(final))
	for _, change := range []func(*openAIWSUpgradeBody){
		func(b *openAIWSUpgradeBody) { b.direct = false }, func(b *openAIWSUpgradeBody) { b.shape.calls = 0 },
		func(b *openAIWSUpgradeBody) { b.opaque = true }, func(b *openAIWSUpgradeBody) { b.sess.omitted.invalid = true },
		func(b *openAIWSUpgradeBody) { b.sess.prefix = nil }, func(b *openAIWSUpgradeBody) { b.sess.key = "" },
		func(b *openAIWSUpgradeBody) { b.sess.responseID = "" }, func(b *openAIWSUpgradeBody) { delete(b.turn.fields, "model") },
	} {
		b := newBody()
		change(b)
		require.False(t, b.keepToolTransport(final))
	}
	for _, data := range []string{`{}`, `{"response":{"status":"completed","usage":{"input_tokens":127999}}}`, `{"response":{"status":"failed","usage":{"input_tokens":222222}}}`} {
		require.False(t, newBody().keepToolTransport([]byte(data)))
	}
}

func TestOpenAIWSUpgradeIdleDoesNotExtendLease(t *testing.T) {
	probes := 0
	u, s, c := wsIdleFixture(func(ctx context.Context) error { probes++; _, ok := ctx.Deadline(); require.True(t, ok); return nil })
	last := s.lastUsed
	u.checkIdle(s, last)
	require.Equal(t, 1, probes)
	require.Equal(t, last, s.lastUsed)
	require.NotNil(t, s.idle)
	s.idle.Stop()
	u.checkIdle(s, last.Add(-time.Second))
	s.busy = true
	u.checkIdle(s, last)
	s.busy = false
	require.Equal(t, 1, probes)
	s.lastUsed = time.Now().Add(-openAIWSUpgradeIdleTTL)
	u.checkIdle(s, s.lastUsed)
	u.checkIdle(s, s.lastUsed)
	require.Equal(t, 1, c.closed)
	require.Empty(t, u.sessions)
	require.Equal(t, 1, probes)
}
func TestOpenAIWSUpgradeIdleDisconnect(t *testing.T) {
	u, s, c := wsIdleFixture(func(context.Context) error { return errors.New("closed") })
	u.checkIdle(s, s.lastUsed)
	require.Equal(t, 1, c.closed)
	require.Empty(t, u.sessions)
	require.Nil(t, u.checkout(context.Background(), &openAIWSUpgradeTurn{key: "test", parent: "parent"}))
}

func TestOpenAIWSUpgradeIdleOwnership(t *testing.T) {
	started, done, unblock := make(chan struct{}), make(chan struct{}), make(chan struct{})
	u, s, c := wsIdleFixture(func(ctx context.Context) error {
		close(started)
		select {
		case <-unblock:
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	})
	go func() { defer close(done); u.checkIdle(s, s.lastUsed) }()
	<-started
	u.mu.Lock()
	candidate := longestIdleOpenAIWSUpgradeSession(u.sessions["test"])
	u.mu.Unlock()
	require.Nil(t, candidate)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	turn := &openAIWSUpgradeTurn{key: "test", parent: "parent"}
	require.Nil(t, u.checkout(ctx, turn))
	ctx2, cancel2 := context.WithTimeout(context.Background(), 10*time.Millisecond)
	defer cancel2()
	require.Nil(t, u.checkout(ctx2, turn))
	require.ErrorIs(t, ctx2.Err(), context.DeadlineExceeded)
	close(unblock)
	<-done
	require.Equal(t, 1, s.idlePongs)
	c.probe = func(context.Context) error { t.Fatal("double Ping"); return nil }
	require.Nil(t, u.checkout(context.Background(), &openAIWSUpgradeTurn{key: "other", parent: "parent"}))
	require.Same(t, s, u.checkout(context.Background(), turn))
	u.release(s, false)
	require.Equal(t, 1, c.closed)
}
