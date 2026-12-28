//go:build unit

package service

import (
	"context"
	"strings"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/pkg/ctxkey"
	"github.com/stretchr/testify/require"
)

type officeBaselineCase struct {
	name string
	body string
	want bool
}

func officeBaselineCases() []officeBaselineCase {
	const docx = "application/vnd.openxmlformats-officedocument.wordprocessingml.document"
	const xlsx = "application/vnd.openxmlformats-officedocument.spreadsheetml.sheet"
	// Base64 的字符集包含字母和斜杠，附件数据里可能恰好出现这些字样。
	filler := strings.Repeat("QUJDapplication/mswordRC9hfilenameQQ", 4000)
	return []officeBaselineCase{
		{"gemini inlineData docx", `{"contents":[{"role":"user","parts":[{"inlineData":{"mimeType":"` + docx + `","data":"UEsDBA=="}},{"text":"读一下"}]}]}`, true},
		{"gemini snake case xlsx", `{"contents":[{"parts":[{"inline_data":{"mime_type": "` + xlsx + `","data":"UEsDBA=="}}]}]}`, true},
		{"gemini legacy doc", `{"contents":[{"parts":[{"inlineData":{"mimeType":"application/msword","data":"0M8R4A=="}}]}]}`, true},
		{"gemini legacy xls", `{"contents":[{"parts":[{"inlineData":{"mimeType":"application/vnd.ms-excel","data":"0M8R4A=="}}]}]}`, true},
		{"gemini legacy ppt", `{"contents":[{"parts":[{"inlineData":{"data":"0M8R4A==","mimeType":"application/vnd.ms-powerpoint"}}]}]}`, true},
		{"gemini odt", `{"contents":[{"parts":[{"inlineData":{"mimeType":"application/vnd.oasis.opendocument.text","data":"UEsDBA=="}}]}]}`, true},
		{"gemini rtf", `{"contents":[{"parts":[{"inlineData":{"mimeType":"application/rtf","data":"e1xydGY="}}]}]}`, true},
		{"mime is case insensitive", `{"contents":[{"parts":[{"inlineData":{"mimeType":"application/VND.OpenXMLFormats-OfficeDocument.presentationml.presentation","data":"UEsDBA=="}}]}]}`, true},
		{"mime with parameter", `{"contents":[{"parts":[{"inlineData":{"mimeType":"application/msword; charset=binary","data":"0M8R4A=="}}]}]}`, true},
		{"office after a large attachment", `{"contents":[{"parts":[{"inlineData":{"mimeType":"audio/wav","data":"` + filler + `"}},{"inlineData":{"mimeType":"` + docx + `","data":"UEsDBA=="}}]}]}`, true},
		{"chat file data url", `{"messages":[{"role":"user","content":[{"type":"file","file":{"filename":"report.bin","file_data":"data:` + docx + `;base64,UEsDBA=="}}]}]}`, true},
		{"responses input_file by filename", `{"input":[{"role":"user","content":[{"type":"input_file","filename":"Q4 报表.XLSX","file_data":"UEsDBA=="}]}]}`, true},
		{"responses input_file filename with spaces", `{"input":[{"content":[{"type":"input_file","filename" : "a.docx","file_data":"UEsDBA=="}]}]}`, true},
		{"messages document media_type", `{"messages":[{"role":"user","content":[{"type":"document","source":{"type":"base64","media_type":"` + xlsx + `","data":"UEsDBA=="}}]}]}`, true},

		{"pdf", `{"contents":[{"parts":[{"inlineData":{"mimeType":"application/pdf","data":"JVBERg=="}}]}]}`, false},
		{"json and octet-stream", `{"contents":[{"parts":[{"inlineData":{"mimeType":"application/json","data":"e30="}},{"inlineData":{"mimeType":"application/octet-stream","data":"AAAA"}}]}]}`, false},
		{"image and audio", `{"contents":[{"parts":[{"inlineData":{"mimeType":"image/png","data":"iVBORw=="}},{"inlineData":{"mimeType":"audio/wav","data":"` + filler + `"}}]}]}`, false},
		{"plain text mentions the type", `{"contents":[{"parts":[{"text":"application/msword 和 ` + docx + ` 有什么区别？"}]}]}`, false},
		{"text starts with the type", `{"contents":[{"parts":[{"text":"application/msword is a media type"}]}]}`, false},
		{"text quotes a mimeType pair", `{"contents":[{"parts":[{"text":"示例：{\"mimeType\":\"application/msword\",\"data\":\"...\"}"}]}]}`, false},
		{"text quotes a data url", `{"messages":[{"role":"user","content":"为什么 \"data:` + docx + `;base64,UEsDBA==\" 读不了"}]}`, false},
		{"text quotes a filename pair", `{"messages":[{"role":"user","content":"请求里写的是 \"filename\":\"a.docx\""}]}`, false},
		{"pdf filename", `{"input":[{"content":[{"type":"input_file","filename":"notes.docx.pdf","file_data":"JVBERg=="}]}]}`, false},
		{"function named filename", `{"tools":[{"functionDeclarations":[{"name":"filename","parameters":{"type":"OBJECT","properties":{"filename":{"type":"STRING","description":"例如 a.docx"}}}}]}]}`, false},
		{"rtf-like subtype", `{"contents":[{"parts":[{"inlineData":{"mimeType":"application/rtf+xml","data":"AAAA"}}]}]}`, false},
		{"mswordx subtype", `{"contents":[{"parts":[{"inlineData":{"mimeType":"application/mswordx","data":"AAAA"}}]}]}`, false},
		{"truncated body", `{"contents":[{"parts":[{"inlineData":{"mimeType":"application/vnd.openxmlformats-officedocument.`, false},
		{"empty", ``, false},
	}
}

func TestDetectRequestFeatures_OfficeDocument(t *testing.T) {
	for _, tc := range officeBaselineCases() {
		t.Run(tc.name, func(t *testing.T) {
			features := DetectRequestFeatures([]byte(tc.body))
			if tc.want {
				require.Equal(t, []string{RequestFeatureOfficeDocument}, features)
			} else {
				require.Empty(t, features)
			}
		})
	}
}

func TestAccountUnsupportedRequestFeatures(t *testing.T) {
	require.Nil(t, (*Account)(nil).UnsupportedRequestFeatures())
	require.Nil(t, (&Account{}).UnsupportedRequestFeatures())
	require.Nil(t, (&Account{Extra: map[string]any{AccountExtraUnsupportedRequestFeatures: []any{}}}).UnsupportedRequestFeatures())
	require.Nil(t, (&Account{Extra: map[string]any{AccountExtraUnsupportedRequestFeatures: "office_document"}}).UnsupportedRequestFeatures(), "只接受列表")
	require.Nil(t, (&Account{Extra: map[string]any{AccountExtraUnsupportedRequestFeatures: []any{"something_else", 7}}}).UnsupportedRequestFeatures(), "未知值不生效")
	require.Equal(t, []string{RequestFeatureOfficeDocument},
		(&Account{Extra: map[string]any{AccountExtraUnsupportedRequestFeatures: []any{" Office_Document ", "office_document"}}}).UnsupportedRequestFeatures())
	require.Equal(t, []string{RequestFeatureOfficeDocument},
		(&Account{Extra: map[string]any{AccountExtraUnsupportedRequestFeatures: []string{"office_document"}}}).UnsupportedRequestFeatures())
}

func TestRequestFeatureVetoReason(t *testing.T) {
	fallback := &Account{ID: 2, Extra: map[string]any{AccountExtraUnsupportedRequestFeatures: []any{"office_document"}}}
	primary := &Account{ID: 1}
	office := WithRequestFeatures(context.Background(), []string{RequestFeatureOfficeDocument})

	vetoed, reason := requestFeatureVetoReason(office, fallback)
	require.True(t, vetoed)
	require.Equal(t, "request_feature_unsupported", reason)

	vetoed, _ = requestFeatureVetoReason(office, primary)
	require.False(t, vetoed)
	vetoed, _ = requestFeatureVetoReason(context.Background(), fallback)
	require.False(t, vetoed, "没有特征的请求不受影响")
	vetoed, _ = requestFeatureVetoReason(office, nil)
	require.False(t, vetoed)
	require.Equal(t, context.Background(), WithRequestFeatures(context.Background(), nil), "无特征时不包装 ctx")
}

// requestFeatureGeminiFixture：原生 Gemini 分组的主上游（优先级 1）和兜底上游（优先级 10，
// 声明读不了 Office 文档），走负载感知选号。
func newRequestFeatureGeminiFixture(sessionBindings map[string]int64) *affinityScheduleFixture {
	f := newAffinityScheduleFixture(sessionBindings)
	f.repo.accounts = []Account{
		{ID: 1, Platform: PlatformGemini, Type: AccountTypeAPIKey, Priority: 1, Status: StatusActive, Schedulable: true, Concurrency: 2},
		{
			ID: 2, Platform: PlatformGemini, Type: AccountTypeAPIKey, Priority: 10, Status: StatusActive, Schedulable: true, Concurrency: 50,
			Extra: map[string]any{AccountExtraUnsupportedRequestFeatures: []any{RequestFeatureOfficeDocument}},
		},
	}
	f.repo.accountsByID = map[int64]*Account{}
	for i := range f.repo.accounts {
		f.repo.accountsByID[f.repo.accounts[i].ID] = &f.repo.accounts[i]
	}
	return f
}

const requestFeatureTestModel = "gemini-2.5-pro"

func requestFeatureGeminiCtx(features ...string) context.Context {
	ctx := context.WithValue(context.Background(), ctxkey.ForcePlatform, PlatformGemini)
	return WithRequestFeatures(ctx, features)
}

func TestSelectAccountWithLoadAwareness_RequestFeature_PlainRequestStillOverflows(t *testing.T) {
	f := newRequestFeatureGeminiFixture(nil)
	f.concurrencyCache.loadMap = map[int64]*AccountLoadInfo{1: {AccountID: 1, CurrentConcurrency: 2, LoadRate: 100}}

	result, err := f.svc.SelectAccountWithLoadAwareness(requestFeatureGeminiCtx(), nil, "s-plain", requestFeatureTestModel, nil, "", 0)
	require.NoError(t, err)
	require.Equal(t, int64(2), result.Account.ID, "主上游满时普通请求照常溢出到兜底")
	require.True(t, result.Acquired)
}

func TestSelectAccountWithLoadAwareness_RequestFeature_OfficeRequestWaitsForPrimary(t *testing.T) {
	f := newRequestFeatureGeminiFixture(nil)
	f.concurrencyCache.loadMap = map[int64]*AccountLoadInfo{1: {AccountID: 1, CurrentConcurrency: 2, LoadRate: 100}}

	result, err := f.svc.SelectAccountWithLoadAwareness(requestFeatureGeminiCtx(RequestFeatureOfficeDocument), nil, "s-office", requestFeatureTestModel, nil, "", 0)
	require.NoError(t, err)
	require.Equal(t, int64(1), result.Account.ID, "带 Office 文档的请求不溢出到读不了它的兜底")
	require.False(t, result.Acquired)
	require.NotNil(t, result.WaitPlan)
	require.Equal(t, int64(1), result.WaitPlan.AccountID)
	require.NotEqual(t, int64(2), f.cache.sessionBindings["s-office"])
}

func TestSelectAccountWithLoadAwareness_RequestFeature_OfficeRequestUsesPrimaryWhenFree(t *testing.T) {
	f := newRequestFeatureGeminiFixture(nil)

	result, err := f.svc.SelectAccountWithLoadAwareness(requestFeatureGeminiCtx(RequestFeatureOfficeDocument), nil, "s-office", requestFeatureTestModel, nil, "", 0)
	require.NoError(t, err)
	require.Equal(t, int64(1), result.Account.ID)
	require.True(t, result.Acquired)
}

func TestSelectAccountWithLoadAwareness_RequestFeature_StickyOnFallbackMovesBack(t *testing.T) {
	f := newRequestFeatureGeminiFixture(map[string]int64{"s-sticky": 2})

	result, err := f.svc.SelectAccountWithLoadAwareness(requestFeatureGeminiCtx(RequestFeatureOfficeDocument), nil, "s-sticky", requestFeatureTestModel, nil, "", 0)
	require.NoError(t, err)
	require.Equal(t, int64(1), result.Account.ID, "会话粘在兜底上，但这一笔带 Office 文档")
	require.True(t, result.Acquired)
	require.Equal(t, int64(1), f.cache.sessionBindings["s-sticky"], "会话改绑到主上游")
}

func TestSelectAccountWithLoadAwareness_RequestFeature_StickyOnFallbackKeptForPlainRequest(t *testing.T) {
	f := newRequestFeatureGeminiFixture(map[string]int64{"s-sticky": 2})

	result, err := f.svc.SelectAccountWithLoadAwareness(requestFeatureGeminiCtx(), nil, "s-sticky", requestFeatureTestModel, nil, "", 0)
	require.NoError(t, err)
	require.Equal(t, int64(2), result.Account.ID, "普通请求的粘性不变")
	require.Equal(t, int64(2), f.cache.sessionBindings["s-sticky"])
}

func TestSelectAccountWithLoadAwareness_RequestFeature_PrimaryFailedLeavesNoAccount(t *testing.T) {
	f := newRequestFeatureGeminiFixture(nil)

	result, err := f.svc.SelectAccountWithLoadAwareness(requestFeatureGeminiCtx(RequestFeatureOfficeDocument), nil, "s-office", requestFeatureTestModel, map[int64]struct{}{1: {}}, "", 0)
	require.ErrorIs(t, err, ErrNoAvailableAccounts, "主上游本次已失败时不换到兜底")
	require.Nil(t, result)

	result, err = f.svc.SelectAccountWithLoadAwareness(requestFeatureGeminiCtx(), nil, "s-plain", requestFeatureTestModel, map[int64]struct{}{1: {}}, "", 0)
	require.NoError(t, err)
	require.Equal(t, int64(2), result.Account.ID, "普通请求失败后照常换到兜底")
}
