package service

import (
	"bytes"
	"context"
	"crypto/sha256"
	"strconv"
	"strings"

	"github.com/Wei-Shaw/sub2api/internal/pkg/logger"
	"github.com/tidwall/gjson"
)

// Set with -ldflags -X to a CSV of provider account IDs. Empty by default.
// The ledger and all routing decisions remain independent of this observation.
var codexMeterAccounts string

type codexMeterObservation struct {
	account                                          int64
	frames, declared, terminal, terminalModel, usage int
	input, cached, output, reasoning, prior          int64
}

func newCodexMeterObservation(a *Account) *codexMeterObservation {
	if a == nil || codexMeterAccounts == "" || a.ID <= 0 {
		return nil
	}
	id := strconv.FormatInt(a.ID, 10)
	for _, s := range strings.Split(codexMeterAccounts, ",") {
		if strings.TrimSpace(s) == id {
			return &codexMeterObservation{account: a.ID, input: -1, cached: -1, output: -1, reasoning: -1, prior: -1}
		}
	}
	return nil
}

// Absent is -1, distinct from an explicit zero. No strings from the provider
// are copied into logs, including model IDs and response IDs.
func meterNumber(u gjson.Result, keys ...string) int64 {
	for _, k := range keys {
		v := u.Get(k)
		if v.Type == gjson.Number {
			if n, err := strconv.ParseInt(v.Raw, 10, 64); err == nil && n >= 0 {
				return n
			}
		}
	}
	return -1
}

func (m *codexMeterObservation) observe(b []byte, terminal, declared bool) {
	m.frames++
	if declared {
		m.declared++
	}
	if terminal {
		m.terminal++
		if declared {
			m.terminalModel++
		}
	}
	if !terminal && !bytes.Contains(b, []byte(`"usage"`)) {
		return
	}
	u := gjson.GetBytes(b, "response.usage")
	if !u.IsObject() {
		u = gjson.GetBytes(b, "usage")
	}
	if !u.IsObject() {
		return
	}
	m.usage++
	m.input = meterNumber(u, "input_tokens", "prompt_tokens")
	m.cached = meterNumber(u, "input_tokens_details.cached_tokens", "prompt_tokens_details.cached_tokens")
	m.output = meterNumber(u, "output_tokens", "completion_tokens")
	if m.reasoning >= 0 {
		m.prior = m.reasoning
	}
	m.reasoning = meterNumber(u, "output_tokens_details.reasoning_tokens", "completion_tokens_details.reasoning_tokens")
}

// Compare a raw provider count with the whole ingress envelope, not just the
// latest turn. This is a conservative diagnostic, never a billing input.
func meterBaseline(body []byte, input int64) (eligible int, local int) {
	if input < 0 || len(body) == 0 {
		return 0, -1
	}
	for _, k := range []string{"previous_response_id", "conversation", "input_image", "image_url", "input_audio", "input_file", "file_id", "file_data", "encrypted_content", "computer_screenshot", "web_search", "file_search", "input_video", "image_generation"} {
		if bytes.Contains(body, []byte(k)) {
			return 0, -1
		}
	}
	if len(body) > 65536 || input < 256 {
		return 1, -1
	}
	codec, err := openAIInputTokensCodecForModel("gpt-6")
	if err != nil {
		return 1, -1
	}
	n, err := codec.Count(string(body))
	if err != nil {
		return 1, -1
	}
	return 1, n
}

func (m *codexMeterObservation) finish(ctx context.Context, o *upstreamResponseModelObserver, body []byte) {
	// Diagnostic failures must never modify the response or interrupt settlement.
	defer func() {
		if recover() != nil {
			logger.LegacyPrintf("service.codex_meter", "meter_observation_unavailable")
		}
	}()
	if m.frames == 0 {
		return
	}
	key := resolveUsageBillingRequestID(ctx, "")
	if !strings.HasPrefix(key, "client:") && !strings.HasPrefix(key, "local:") {
		return
	}
	h := sha256.Sum256([]byte(key))
	eligible, local := meterBaseline(body, m.input)
	logger.LegacyPrintf("service.codex_meter", "codex_meter_v1 %x %d %d %d %d %d %d %d %d %d %d %d %d %d %d %t end",
		h[:12], m.account, m.frames, m.declared, m.terminal, m.terminalModel, m.usage, m.input, m.cached, m.output, m.reasoning, m.prior, len(body), eligible, local, o.conflict)
}
