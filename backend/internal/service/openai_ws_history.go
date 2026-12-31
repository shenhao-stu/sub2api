package service

import (
	"crypto/sha256"
	"encoding/binary"
	"time"
)

const (
	wsHistoryMinBytes = 64 << 10
	wsHistoryMaxItems = 2048 // at most 64 KiB of item digests per pooled socket
)

// wsHistoryPrefix is an immutable memo of the *input* only. A hit saves
// canonicalization, never selects a socket or establishes continuity. Even
// when a sibling shares this prefix, choose and extends still compare the
// complete semantic history and options. No request bytes are retained.
type wsHistoryPrefix struct {
	raw   [sha256.Size]byte
	items [][sha256.Size]byte
}

func (u *openAIWSUpgrader) latestHistory(key string) *wsHistoryPrefix {
	u.mu.Lock()
	defer u.mu.Unlock()
	now := time.Now()
	var newest *openAIWSUpgradeSession
	for _, s := range u.sessions[key] {
		if s.busy || s.responseID == "" || s.prefix == nil ||
			now.Sub(s.lastUsed) >= openAIWSUpgradeIdleTTL || now.Sub(s.createdAt) >= openAIWSUpgradeMaxAge {
			continue
		}
		if newest == nil || s.lastUsed.After(newest.lastUsed) {
			newest = s
		}
	}
	if newest == nil {
		return nil
	}
	return newest.prefix
}

// Length framing makes the byte comparison unambiguous. Hash once,
// checking for the previous input at its exact item boundary. A miss
// falls back to the same decoder as a cold turn, including invalid items.
func (u *openAIWSUpgrader) reuseHistory(t *openAIWSUpgradeTurn, dst [][sha256.Size]byte) (*wsHistoryPrefix, int) {
	if u == nil || t.key == "" || len(t.fields["input"]) < wsHistoryMinBytes {
		return nil, 0
	}
	input := t.input[:min(len(t.input), wsHistoryMaxItems)]
	sz := 0
	for _, raw := range input {
		sz += len(raw)
	}
	if sz < wsHistoryMinBytes {
		return nil, 0
	}
	prev := u.latestHistory(t.key)
	h := sha256.New()
	var size [8]byte
	var rawHash [sha256.Size]byte
	start := 0
	for i, raw := range input {
		binary.LittleEndian.PutUint64(size[:], uint64(len(raw)))
		h.Write(size[:])
		h.Write(raw)
		if prev != nil && i+1 == len(prev.items) {
			h.Sum(rawHash[:0])
			if rawHash == prev.raw {
				start = copy(dst, prev.items)
			}
		}
	}
	h.Sum(rawHash[:0])
	return &wsHistoryPrefix{raw: rawHash}, start
}
