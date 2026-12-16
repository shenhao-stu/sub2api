package service

import (
	"encoding/json"
	"github.com/Wei-Shaw/sub2api/internal/pkg/apicompat"
)

func grokSearchMeter(count int) *apicompat.ServerToolUsage {
	if count <= 0 {
		return nil
	}
	return &apicompat.ServerToolUsage{WebSearchRequests: count}
}

func grokResponseSearchCount(account *Account, response *apicompat.ResponsesResponse) int {
	if account == nil || !account.IsGrok() || response == nil {
		return 0
	}
	data, err := json.Marshal(response)
	if err != nil {
		return 0
	}
	return countGrokNativeSearchCallsFromJSONBytes(data)
}

// relaysSearchCount reports whether the searches of a turn are told to the
// caller and go no further. The Gemini relay (told by the model, as its Chat
// delivery is) lists them as Grok does, but its caller prices them: this
// ledger does not meter, charge or receipt them, and a failed turn tells none.
func relaysSearchCount(account *Account, models ...string) bool {
	return account != nil && !account.IsGrok() && newGeminiChatDelivery(models...).enabled
}

func relayedSearchCount(account *Account, response *apicompat.ResponsesResponse, models ...string) int {
	if !relaysSearchCount(account, models...) || response == nil {
		return 0
	}
	data, err := json.Marshal(response)
	if err != nil {
		return 0
	}
	return countGrokNativeSearchCallsFromJSONBytes(data)
}

func hasMeteredSearch(usage *OpenAIUsage) bool {
	return usage != nil && usage.ServerToolUse != nil && usage.ServerToolUse.WebSearchRequests > 0
}
