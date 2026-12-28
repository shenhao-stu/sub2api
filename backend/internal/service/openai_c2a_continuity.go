package service

import (
	"bytes"
	"errors"
	"net/url"
	"strings"

	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

// A C2A Responses envelope is local to its issuer. Operators opt in only
// its original API-key path with account.extra.openai_c2a_state_origin,
// e.g. "https://provider.example". Bind this to the configured upstream so
// a later URL change cannot silently grant the new origin access.
func acceptsC2AState(account *Account) bool {
	if account == nil || (!account.IsOpenAIApiKey() && account.Type != AccountTypeUpstream) {
		return false
	}
	origin := strings.TrimSpace(account.GetExtraString("openai_c2a_state_origin"))
	if origin == "" {
		return false
	}
	u, err := url.Parse(account.GetOpenAIBaseURL())
	if err != nil || u.Scheme != "https" || u.Hostname() == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" || u.ForceQuery {
		return false
	}
	switch u.EscapedPath() {
	case "", "/", "/v1", "/v1/":
	default:
		return false
	}
	host := strings.TrimSuffix(strings.ToLower(u.Host), ":443")
	return strings.TrimSuffix(strings.TrimSuffix(strings.ToLower(origin), "/"), ":443") == "https://"+host
}

var errC2AContext = errors.New("This conversation contains provider-specific context that cannot be transferred. Continue on the original route or start a new conversation with the required context.")

// Derive an attempt-local wire body. Only optional reasoning items bearing an
// exact provider marker are disposable. Preserve message, tool and native
// reasoning bytes (including large integers) and never edit a signed value.
func normalizeC2AState(body []byte, account *Account) ([]byte, bool, error) {
	if account == nil || !account.IsOpenAI() || (!bytes.Contains(body, []byte("c2a_v5")) && !bytes.Contains(body, []byte(`\u00`))) || acceptsC2AState(account) {
		return body, false, nil
	}
	input := gjson.GetBytes(body, "input")
	if !input.IsArray() {
		return body, false, nil
	}
	var omit []int
	index := 0
	blocked := false
	input.ForEach(func(_, item gjson.Result) bool {
		pos := index
		index++
		if !item.IsObject() {
			return true
		}
		state := item.Get("encrypted_content")
		if state.Type != gjson.String || (!strings.HasPrefix(state.Str, "c2a_v51_encrypted:") && !strings.HasPrefix(state.Str, "c2a_v50_encrypted:")) {
			return true
		}
		// Compactions may be the only record of earlier messages. Do not
		// discard them or forward unknown opaque state across providers.
		if item.Get("type").String() != "reasoning" {
			blocked = true
			return false
		}
		omit = append(omit, pos)
		return true
	})
	if blocked {
		return body, false, errC2AContext
	}
	if len(omit) == 0 {
		return body, false, nil
	}
	if len(omit) == index || strings.TrimSpace(gjson.GetBytes(body, "previous_response_id").String()) != "" {
		return body, false, errC2AContext
	}
	// Allocate a replacement only after identifying a foreign envelope.
	kept := make([]byte, 1, len(input.Raw))
	kept[0] = '['
	index = 0
	input.ForEach(func(_, item gjson.Result) bool {
		if len(omit) > 0 && index == omit[0] {
			omit = omit[1:]
		} else {
			if len(kept) > 1 {
				kept = append(kept, ',')
			}
			kept = append(kept, item.Raw...)
		}
		index++
		return true
	})
	out, err := sjson.SetRawBytes(body, "input", append(kept, ']'))
	if err != nil {
		return body, false, errC2AContext
	}
	return out, true, nil
}
