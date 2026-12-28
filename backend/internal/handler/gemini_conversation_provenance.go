package handler

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"strconv"
	"strings"
	"time"

	"github.com/tidwall/gjson"
)

const (
	geminiConversationProvenanceKeyPrefix = "gemini:conv:"
	// geminiConversationIDMaxBytes bounds the client supplied conversation id.
	geminiConversationIDMaxBytes = 256
	// geminiConversationProvenanceWriteTimeout bounds the record write, which runs
	// after the response and must not hold the request open on a slow cache.
	geminiConversationProvenanceWriteTimeout = 2 * time.Second
)

// geminiConversationProvenanceKey returns the cache key under which the account
// that last served a native Gemini conversation is recorded, or "" when the
// request names no usable conversation.
//
// The conversation is the top-level string field conversationId, which a client
// keeps constant across the turns of one conversation. Surrounding whitespace is
// dropped and the id must then be 1 to 256 bytes long; any other type, a nested
// field of the same name and a body that is not a JSON object yield no key. The
// API key id is hashed into the key, so two API keys never share a record even
// when they send the same id.
//
// The key only says where the thought signatures of a conversation came from.
// It is not a sticky session key and must not be passed to account selection.
func geminiConversationProvenanceKey(apiKeyID int64, body []byte) string {
	// gjson skips anything in front of the first object or array, so the root
	// type is checked here; only the one field is read, the body is not decoded.
	trimmed := bytes.TrimLeft(body, " \t\r\n")
	if len(trimmed) == 0 || trimmed[0] != '{' {
		return ""
	}
	value := gjson.GetBytes(trimmed, "conversationId")
	if value.Type != gjson.String {
		return ""
	}
	conversationID := strings.TrimSpace(value.String())
	if conversationID == "" || len(conversationID) > geminiConversationIDMaxBytes {
		return ""
	}
	sum := sha256.Sum256([]byte(strconv.FormatInt(apiKeyID, 10) + ":" + conversationID))
	return geminiConversationProvenanceKeyPrefix + hex.EncodeToString(sum[:])[:32]
}

// geminiActionProducesThoughtSignatures reports whether a successful call of the
// action returns content, and with it thought signatures bound to the serving
// account. Other actions, such as countTokens, say nothing about where the
// signatures in a conversation came from.
func geminiActionProducesThoughtSignatures(action string) bool {
	return action == "generateContent" || action == "streamGenerateContent"
}
