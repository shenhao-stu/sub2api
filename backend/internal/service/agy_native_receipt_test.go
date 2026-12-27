//go:build unit

package service

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/pkg/ctxkey"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

const agyWireID = "550e8400-e29b-41d4-a716-446655440000"
const agyClientID = "2c4e888b-836b-4992-9ff1-dc1699488902"
const agyModel = "gemini-4-carbon"
const agyPath = "/v1beta/models/" + agyModel + ":streamGenerateContent"
const agyTool = `data: {"candidates":[{"content":{"role":"model","parts":[{"functionCall":{"id":"a","name":"save","args":{"value":7}}}]},"index":0}],"modelVersion":"gemini-4-carbon","responseId":"r"}` + "\n\n"
const agyText = `data: {"candidates":[{"content":{"role":"model","parts":[{"text":"ok"}]},"index":0}],"modelVersion":"gemini-4-carbon","responseId":"r"}` + "\n\n"
const agyFinal = `data: {"candidates":[{"content":{"role":"model","parts":[]},"index":0,"finishReason":"STOP"}],"modelVersion":"gemini-4-carbon","responseId":"r","usageMetadata":{"promptTokenCount":900,"cachedContentTokenCount":80,"candidatesTokenCount":37,"thoughtsTokenCount":2,"totalTokenCount":939}}` + "\n\n"

type agyFaultWriter struct {
	gin.ResponseWriter
	short bool
}

func (w agyFaultWriter) WriteString(s string) (int, error) {
	if w.short {
		return 0, nil
	}
	return 0, io.ErrClosedPipe
}

type agyModify func(*gin.Context, *Account, *http.Response)

func agyRun(t *testing.T, wire string, modify agyModify, before func(*recordUsageCoreInput)) (*UsageReceipt, *ForwardResult) {
	t.Helper()
	return agyRunAs(t, agyModel, wire, modify, before)
}

func agyRunAs(t *testing.T, model, wire string, modify agyModify, before func(*recordUsageCoreInput)) (*UsageReceipt, *ForwardResult) {
	t.Helper()
	c, rec := newGeminiNativeTestContext(t)
	c.Request.URL.Path = strings.Replace(agyPath, agyModel, model, 1)
	ctx := context.WithValue(c.Request.Context(), ctxkey.ClientRequestID, agyClientID)
	c.Request = c.Request.WithContext(ctx)
	s := newGeminiSignalService("text/event-stream; charset=utf-8", wire)
	resp := s.httpUpstream.(*geminiCompatHTTPUpstreamStub).response
	resp.Header.Set(agyReceiptHeader, agyWireID)
	account := geminiSignalTestAccount()
	account.Extra = map[string]any{AccountExtraUpstreamRequestIDHeader: agyReceiptHeader}
	if modify != nil {
		modify(c, account, resp)
	}
	r, err := s.ForwardNative(ctx, c, account, model, "streamGenerateContent", true, []byte(`{"contents":[{"role":"user","parts":[{"text":"call save"}]}],"tools":[{"functionDeclarations":[{"name":"save"}]}]}`))
	if err != nil {
		require.Nil(t, r)
		return nil, nil
	}
	require.Equal(t, "upstream-req-1", r.RequestID, "the billing identity is unchanged")
	if modify == nil {
		require.Equal(t, wire, rec.Body.String())
	}
	repo := &receiptWriterStub{}
	input := &recordUsageCoreInput{Account: account, APIKey: &APIKey{ID: 11}, Result: r, InboundEndpoint: AGYNativeReceiptEndpoint}
	if before != nil {
		before(input)
	}
	(&GatewayService{usageLogRepo: repo}).recordProviderUsageReceipt(ctx, input)
	if repo.receipt != nil {
		require.Equal(t, int64(11), repo.key)
	}
	return repo.receipt, r
}

func TestAGYNativeEvidenceKeepsWholeTool(t *testing.T) {
	for _, wire := range []string{agyTool + agyFinal,
		": keep-alive\n\n" + strings.Replace(agyText, `"text":"ok"`, `"text":"t","thought":true`, 1) + agyTool + agyFinal,
		strings.ReplaceAll(agyTool+agyFinal, "\n", "\r\n")} {
		proof, r := agyRun(t, wire, nil, nil)
		require.NotNil(t, proof)
		require.True(t, ValidateAGYNativeReceipt(proof))
		require.Equal(t, agyClientID, proof.RequestID)
		require.Equal(t, agyWireID, r.Usage.agyReceiptTurn)
		require.Equal(t, 820, proof.InputTokens)
		require.Equal(t, 80, proof.CacheReadTokens)
		require.Equal(t, 39, proof.OutputTokens)
		require.Equal(t, 2, proof.ReasoningTokens)
		require.Equal(t, r.Usage.OutputTokens, proof.OutputTokens)
	}
}

func TestAGYNativeEvidenceRejectsUncertainStreams(t *testing.T) {
	change := func(from, to string) string { return agyTool + strings.Replace(agyFinal, from, to, 1) }
	for name, wire := range map[string]string{
		"text only with possible early meter": agyText + agyFinal,
		"undeclared tool":                     strings.Replace(agyTool, "save", "not_offered", 1) + agyFinal,
		"wrong effort":                        strings.ReplaceAll(agyTool+agyFinal, agyModel, agyModel+"-medium"),
		"no final":                            agyTool,
		"no body":                             agyFinal,
		"incomplete event":                    agyTool + strings.TrimSuffix(agyFinal, "\n"),
		"two finals":                          agyTool + agyFinal + agyFinal,
		"incomplete tool":                     strings.Replace(agyText, `"text":"ok"`, `"functionCall":{"name":"x","partialArgs":[],"willContinue":true}`, 1) + agyFinal,
		"thought only":                        strings.Replace(agyText, `"text":"ok"`, `"text":"t","thought":true`, 1) + agyFinal,
		"blank only":                          strings.Replace(agyText, `"ok"`, `"  "`, 1) + agyFinal,
		"image":                               strings.Replace(agyText, `"text":"ok"`, `"inlineData":{"data":"YQ=="}`, 1) + agyFinal,
		"interim plus final":                  strings.Replace(agyText, `"modelVersion"`, `"usageMetadata":{"promptTokenCount":900},"modelVersion"`, 1) + agyFinal,
		"filtered":                            change("STOP", "SAFETY"),
		"incomplete":                          change("STOP", "MAX_TOKENS"),
		"no stop":                             change(`,"finishReason":"STOP"`, ""),
		"no usage":                            change("usageMetadata", "other"),
		"error after final":                   agyTool + agyFinal + "data: {\"error\":{}}\n\n",
		"post terminal":                       agyTool + agyFinal + agyText,
		"truncated SSE":                       agyTool + agyFinal + "data: {",
		"alias":                               change(`"totalTokenCount"`, `"prompt_token_count":900,"totalTokenCount"`),
		"duplicate":                           change(`"promptTokenCount"`, `"promptTokenCount":900,"promptTokenCount"`),
		"total conflict":                      change("939", "940"),
		"cached conflict":                     change("80", "901"),
		"fraction":                            change("37", "37.5"),
		"zero generated":                      change("37", "0"),
		"missing prompt":                      change(`"promptTokenCount":900,`, ""),
		"estimated":                           change(`"totalTokenCount"`, `"estimated":true,"totalTokenCount"`),
		"grounding":                           change(`"finishReason"`, `"groundingMetadata":{},"finishReason"`),
		"extra bucket":                        change(`"totalTokenCount"`, `"toolUsePromptTokenCount":1,"totalTokenCount"`),
		"response conflict":                   change(`"r"`, `"s"`),
		"model conflict":                      change(agyModel, "gemini-4-neon"),
		"invalid SSE":                         "event: error\n" + agyTool + agyFinal,
	} {
		t.Run(name, func(t *testing.T) { proof, _ := agyRun(t, wire, nil, nil); require.Nil(t, proof) })
	}
}

func TestAGYNativeEvidenceRequiresTrustedOriginAndDelivery(t *testing.T) {
	for name, modify := range map[string]agyModify{
		"unknown account": func(_ *gin.Context, a *Account, _ *http.Response) { a.Extra = nil },
		"no upstream id":  func(_ *gin.Context, _ *Account, r *http.Response) { r.Header.Del(agyReceiptHeader) },
		"bad version": func(_ *gin.Context, _ *Account, r *http.Response) {
			r.Header.Set(agyReceiptHeader, strings.Replace(agyWireID, "41d4", "11d4", 1))
		},
		"duplicate id": func(_ *gin.Context, _ *Account, r *http.Response) { r.Header.Add(agyReceiptHeader, agyWireID) },
		"bad casing": func(_ *gin.Context, _ *Account, r *http.Response) {
			r.Header.Set(agyReceiptHeader, strings.ToUpper(agyWireID))
		},
		"client echo": func(c *gin.Context, _ *Account, _ *http.Response) { c.Request.Header.Set(agyReceiptHeader, agyWireID) },
		"no client id": func(c *gin.Context, _ *Account, _ *http.Response) {
			c.Request = c.Request.WithContext(context.Background())
		},
		"wrong route":  func(c *gin.Context, _ *Account, _ *http.Response) { c.Request.URL.Path = "/v1/messages" },
		"wrong MIME":   func(_ *gin.Context, _ *Account, r *http.Response) { r.Header.Set("Content-Type", "application/json") },
		"writer error": func(c *gin.Context, _ *Account, _ *http.Response) { c.Writer = agyFaultWriter{c.Writer, false} },
		"short write":  func(c *gin.Context, _ *Account, _ *http.Response) { c.Writer = agyFaultWriter{c.Writer, true} },
		"read error": func(_ *gin.Context, _ *Account, r *http.Response) {
			r.Body = &geminiAbortingStreamBody{data: bytes.NewReader([]byte(agyTool + agyFinal)), abortErr: errors.New("lost terminal TCP")}
		},
		"client aborted": func(c *gin.Context, _ *Account, r *http.Response) {
			ctx, cancel := context.WithCancel(c.Request.Context())
			t.Cleanup(cancel)
			c.Request = c.Request.WithContext(ctx)
			r.Body = &geminiAbortingStreamBody{data: bytes.NewReader([]byte(agyTool + agyFinal)), abortErr: context.Canceled, onAbort: cancel}
		},
	} {
		t.Run(name, func(t *testing.T) {
			proof, r := agyRun(t, agyTool+agyFinal, modify, nil)
			require.Nil(t, proof)
			if name == "client aborted" {
				require.NotNil(t, r)
				require.True(t, r.ClientDisconnect)
			}
			if name == "read error" {
				require.Nil(t, r)
			}
			if r != nil {
				require.Equal(t, 39, r.Usage.OutputTokens)
			}
		})
	}
}

func TestAGYNativeEvidenceChecksAsyncBinding(t *testing.T) {
	for _, fn := range []func(*recordUsageCoreInput){
		func(in *recordUsageCoreInput) { in.Result.SearchCount = 1 },
		func(in *recordUsageCoreInput) { in.Result.ImageCount = 1 },
		func(in *recordUsageCoreInput) { in.Result.AudioUsage = &AudioUsage{} },
		func(in *recordUsageCoreInput) { in.Result.CacheStorageTokenHours = 1 },
		func(in *recordUsageCoreInput) { in.Result.ClientDisconnect = true },
		func(in *recordUsageCoreInput) { in.Result.Usage.OutputTokens++ },
		func(in *recordUsageCoreInput) { in.Result.UpstreamHeaders.Del(agyReceiptHeader) },
		func(in *recordUsageCoreInput) { in.InboundEndpoint = "/v1/messages" },
		func(in *recordUsageCoreInput) { in.OriginalModel = "gemini-4-neon" },
		func(in *recordUsageCoreInput) { in.ForceCacheBilling = true },
		func(in *recordUsageCoreInput) { in.Result.UpstreamResponseModelConflict = true },
	} {
		proof, _ := agyRun(t, agyTool+agyFinal, nil, fn)
		require.Nil(t, proof)
	}
}

// The public AGY native encoder with a synthetic CLI transport produced
// these frames. The response ID is independent of the AGY upstream UUID.
// A plain response with only a pre-STOP estimate also looks like a valid
// final response on this wire. Do not use it.
func TestAGYNativeEncoderFixtures(t *testing.T) {
	const flash = "gemini-3.8-flash"
	const tiered = flash + "-tiered"
	const tool = `data: {"candidates":[{"content":{"role":"model","parts":[{"functionCall":{"id":"one","name":"save","args":{"text":"xxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxx!"}},"thoughtSignature":"c3ludGhldGljIHNpZ25hdHVyZSBmb3IgdG9vbCBhcmd1bWVudHM="}]},"index":0}],"modelVersion":"gemini-3.8-flash-tiered","responseId":"resp_synthetic"}

data: {"candidates":[{"content":{"role":"model","parts":[]},"index":0,"finishReason":"STOP"}],"modelVersion":"gemini-3.8-flash-tiered","responseId":"resp_synthetic","usageMetadata":{"promptTokenCount":900,"candidatesTokenCount":37,"totalTokenCount":939,"cachedContentTokenCount":80,"thoughtsTokenCount":2}}

`
	const pending = `data: {"candidates":[{"content":{"role":"model","parts":[{"functionCall":{"id":"one","name":"save","args":{"text":"xxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxx!"}},"thoughtSignature":"c3ludGhldGljIHNpZ25hdHVyZSBmb3IgdG9vbCBhcmd1bWVudHM="}]},"index":0}],"modelVersion":"gemini-3.8-flash","responseId":"resp_synthetic"}

data: {"candidates":[{"content":{"role":"model","parts":[]},"index":0,"finishReason":"STOP"}],"modelVersion":"gemini-3.8-flash","responseId":"resp_synthetic"}

`
	const interim = `data: {"candidates":[{"content":{"role":"model","parts":[{"text":"ok"}]},"index":0}],"modelVersion":"gemini-4-carbon","responseId":"resp_synthetic"}

data: {"candidates":[{"content":{"role":"model","parts":[]},"index":0,"finishReason":"STOP"}],"modelVersion":"gemini-4-carbon","responseId":"resp_synthetic","usageMetadata":{"promptTokenCount":900,"candidatesTokenCount":1,"totalTokenCount":901,"cachedContentTokenCount":80}}

`
	const parts = `data: {"candidates":[{"content":{"role":"model","parts":[{"functionCall":{"id":"one","name":"save","partialArgs":[{"jsonPath":"$.text","stringValue":"xxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxx","willContinue":true}],"willContinue":true},"thoughtSignature":"c3ludGhldGljIHNpZ25hdHVyZSBmb3IgdG9vbCBhcmd1bWVudHM="}]},"index":0}],"modelVersion":"gemini-4-carbon","responseId":"resp_synthetic"}

data: {"candidates":[{"content":{"role":"model","parts":[{"functionCall":{"id":"one","name":"save","partialArgs":[{"jsonPath":"$.text","stringValue":"!"}],"willContinue":false}}]},"index":0}],"modelVersion":"gemini-4-carbon","responseId":"resp_synthetic"}

data: {"candidates":[{"content":{"role":"model","parts":[]},"index":0,"finishReason":"STOP"}],"modelVersion":"gemini-4-carbon","responseId":"resp_synthetic","usageMetadata":{"promptTokenCount":900,"candidatesTokenCount":37,"totalTokenCount":939,"cachedContentTokenCount":80,"thoughtsTokenCount":2}}

`

	for _, tc := range []struct {
		name, model, wire string
		allowed           bool
	}{
		{"tiered output", flash, tool, true},
		{"base output", tiered, strings.ReplaceAll(tool, tiered, flash), true},
		{"effort mismatch", flash, strings.ReplaceAll(tool, tiered, flash+"-medium"), false},
		{"unverified tool", flash, pending, false},
		{"only interim on text", agyModel, interim, false},
		{"fragmented arguments", agyModel, parts, false},
		{"unsupported tool meter", "gemini-4-neon", strings.ReplaceAll(tool, tiered, "gemini-4-neon"), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			proof, r := agyRunAs(t, tc.model, tc.wire, nil, nil)
			require.NotNil(t, r)
			require.Equal(t, tc.allowed, proof != nil)
			if proof != nil {
				require.Equal(t, tc.model, proof.Model)
				require.Equal(t, 39, proof.OutputTokens)
			}
		})
	}
}
