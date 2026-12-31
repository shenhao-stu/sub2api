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

// Snapshot only immutable pointers, never the session or the original bytes.
// An active branch may install a new prefix outside the lock. Check busy first.
// The pool bounds the number of siblings, and eviction cannot mutate a memo.
func (u *openAIWSUpgrader) historyCandidates(key string) (rows [openAIWSUpgradeMaxPerKey]*wsHistoryPrefix, count int) {
	u.mu.Lock()
	defer u.mu.Unlock()
	now := time.Now()
	var newest time.Time
	for _, s := range u.sessions[key] {
		if s.busy || s.probe != nil || s.key != key || s.responseID == "" || s.prefix == nil ||
			now.Sub(s.lastUsed) >= openAIWSUpgradeIdleTTL || now.Sub(s.createdAt) >= openAIWSUpgradeMaxAge {
			continue
		}
		// Keep the newest eligible entry first for the single-branch lookup.
		rows[count] = s.prefix
		if count == 0 || s.lastUsed.After(newest) {
			rows[0], rows[count] = rows[count], rows[0]
			newest = s.lastUsed
		}
		count++
		if count == len(rows) {
			break
		}
	}
	return rows, count
}

func (u *openAIWSUpgrader) latestHistory(key string) *wsHistoryPrefix {
	rows, _ := u.historyCandidates(key)
	return rows[0]
}

// Length framing makes the byte comparison unambiguous. Hash the input once,
// testing all eligible branches at their exact item boundaries. A miss falls
// back to the same decoder as a cold turn, including invalid items.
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
	rows, count := u.historyCandidates(t.key)
	// Sort this small stack array outside the lock. Equal lengths share one
	// Sum, and only the longest exact hit needs to be copied.
	for i := 1; i < count; i++ {
		for j := i; j > 0 && len(rows[j].items) < len(rows[j-1].items); j-- {
			rows[j], rows[j-1] = rows[j-1], rows[j]
		}
	}
	var match *wsHistoryPrefix
	h := sha256.New()
	var size [8]byte
	var rawHash [sha256.Size]byte
	next := 0
	for next < count && len(rows[next].items) == 0 {
		next++
	}
	for i, raw := range input {
		binary.LittleEndian.PutUint64(size[:], uint64(len(raw)))
		h.Write(size[:])
		h.Write(raw)
		if next == count || i+1 != len(rows[next].items) {
			continue
		}
		h.Sum(rawHash[:0])
		for next < count && len(rows[next].items) == i+1 {
			if rawHash == rows[next].raw {
				match = rows[next]
			}
			next++
		}
	}
	h.Sum(rawHash[:0])
	start := 0
	if match != nil {
		start = copy(dst, match.items)
	}
	return &wsHistoryPrefix{raw: rawHash}, start
}
