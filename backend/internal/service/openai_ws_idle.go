package service

import (
	"context"
	"slices"
	"time"

	"github.com/tidwall/gjson"
)

// A transport may abandon an idle tool turn after ~125s, even though
// the provider can retain the connection for five minutes. Keep the
// original lifetime and caps. Only send control frames, never response.create.
const wsToolPingEvery = 85 * time.Second

func (b *openAIWSUpgradeBody) keepToolTransport(data []byte) bool {
	s := b.sess
	if !b.direct || b.shape.calls == 0 || b.opaque || s.key == "" || s.responseID == "" || s.omitted.invalid || gjson.ParseBytes(b.turn.fields["model"]).Str != "gpt-6.3-astra" {
		return false
	}
	r := gjson.GetBytes(data, "response")
	n := r.Get("usage.input_tokens")
	if r.Get("status").Str != "completed" || n.Type != gjson.Number || n.Int() <= 0 {
		return false
	}
	// A scoped short tool turn can have a valid parent even when the
	// local canonicalization memo is too small to be worthwhile. Keep only
	// a completed single tool turn eligible for the existing bounded Ping.
	// Neither a control frame nor its Pong extends the idle or age limit.
	return (s.prefix != nil && n.Int() >= 128000) ||
		(b.turn.scopedAstra && b.shape.calls == 1 && len(s.items) > 0 && !b.turn.omitted.invalid)
}

func (u *openAIWSUpgrader) armIdleLocked(s *openAIWSUpgradeSession) {
	stamp := s.lastUsed
	d := time.Until(stamp.Add(openAIWSUpgradeIdleTTL))
	if s.warm && d > wsToolPingEvery {
		d = wsToolPingEvery
	}
	if age := time.Until(s.createdAt.Add(openAIWSUpgradeMaxAge)); age < d {
		d = age
	}
	s.idle = time.AfterFunc(d, func() { u.checkIdle(s, stamp) })
}

// lastUsed identifies this exact idle interval. Stop may lose the race
// with checkout and even with a later release. Never advance it on Pong.
func (u *openAIWSUpgrader) checkIdle(s *openAIWSUpgradeSession, stamp time.Time) {
	u.mu.Lock()
	if s.busy || s.probe != nil || s.lastUsed != stamp || !slices.Contains(u.sessions[s.key], s) {
		u.mu.Unlock()
		return
	}
	if time.Since(stamp) >= openAIWSUpgradeIdleTTL || time.Since(s.createdAt) >= openAIWSUpgradeMaxAge {
		u.removeLocked(s)
		u.mu.Unlock()
		closeOpenAIWSUpgradeSession(s)
		return
	}
	if !s.warm {
		u.armIdleLocked(s)
		u.mu.Unlock()
		return
	}
	// Checkout of this one branch waits for the probe. Other sockets and
	// accounts are independent. Eviction also skips this socket during Ping.
	s.probe = make(chan struct{})
	u.mu.Unlock()
	ctx, cancel := context.WithTimeout(context.Background(), openAIWSUpgradePingTimeout)
	err := s.conn.Ping(ctx)
	cancel()
	u.mu.Lock()
	close(s.probe)
	s.probe = nil
	if err != nil || time.Since(stamp) >= openAIWSUpgradeIdleTTL || time.Since(s.createdAt) >= openAIWSUpgradeMaxAge {
		u.removeLocked(s)
		u.mu.Unlock()
		closeOpenAIWSUpgradeSession(s)
		return
	}
	s.lastPong = time.Now()
	s.idlePongs++
	u.armIdleLocked(s)
	u.mu.Unlock()
}
