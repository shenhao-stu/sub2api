//go:build unit

package service

import (
	"bytes"
	"context"
	"encoding/base64"
	"image/png"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

func TestGrokNullInputIsTerminal(t *testing.T) {
	for _, tc := range []struct {
		name, body string
		n, status  int
	}{
		{"explicit null", `{"model":"grok-4.5","input":null}`, 0, 400},
		{"upstream decoder rejected input", `{"model":"grok-4.5","input":"hi"}`, 1, 422},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rec := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(rec)
			c.Request = httptest.NewRequest("POST", "/v1/responses", strings.NewReader(tc.body))
			up := &httpUpstreamRecorder{responses: []*http.Response{{StatusCode: 422, Header: http.Header{}, Body: io.NopCloser(strings.NewReader("{\"error\":\"Failed to deserialize the JSON body into the target type: `input` must be a string or an array of input items, got null\"}"))}}}
			s := &OpenAIGatewayService{httpUpstream: up, accountRepo: &grokQuotaAccountRepo{}}
			result, err := s.forwardGrokResponses(context.Background(), c, grokProtocolAPIKeyAccount(227920), []byte(tc.body), "grok-4.5", false, time.Now())
			require.Error(t, err)
			require.Nil(t, result)
			require.Len(t, up.requests, tc.n)
			require.Equal(t, tc.status, rec.Code)
			require.Equal(t, "input", gjson.Get(rec.Body.String(), "error.param").String())
		})
	}
}

func TestGrok46InlineVisionMinimumSideAndArea(t *testing.T) {
	for _, tc := range []struct{ w, h, x, y int }{{1, 1, 23, 23}, {20, 1, 160, 8}, {8, 8, 24, 24}, {16, 16, 32, 32}, {64, 8, 64, 8}, {1, 513, 1, 513}} {
		uri := pixelTestPNG(t, tc.w, tc.h)
		body := []byte(`{"input":[{"role":"user","content":[{"type":"input_image","image_url":"` + uri + `"}]}]}`)
		out, err := patchGrokResponsesBody(body, "grok-4.6")
		require.NoError(t, err)
		target := gjson.GetBytes(out, "input.0.content.0.image_url").String()
		data, err := base64.StdEncoding.DecodeString(strings.TrimPrefix(target, "data:image/png;base64,"))
		require.NoError(t, err)
		cfg, err := png.DecodeConfig(bytes.NewReader(data))
		require.NoError(t, err)
		require.Equal(t, tc.x, cfg.Width)
		require.Equal(t, tc.y, cfg.Height)
		if tc.x == tc.w && tc.y == tc.h {
			require.Equal(t, uri, target)
		}
	}
}

func TestGrokResponsesInputPreservesContinuationsAndObjectShorthand(t *testing.T) {
	for _, body := range []string{`{"previous_response_id":"resp_fixture"}`, `{"input":""}`, `{"input":[]}`, `{"input":{"role":"user","content":"hi"}}`} {
		require.NoError(t, ValidateGrokResponsesInput([]byte(body)), body)
	}
	for _, body := range []string{`{"input":null}`, `{"input":4}`, `{"input":false}`} {
		require.Error(t, ValidateGrokResponsesInput([]byte(body)), body)
	}
}
