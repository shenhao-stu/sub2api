//go:build unit

package service

import (
	"context"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/stretchr/testify/require"
)

// OpenAI 兼容分组的两条选号路径各有一个逐账号的准入判定，请求特征的否决在两处都要生效。
func newRequestFeatureOpenAIAccounts() (declared, undeclared *Account) {
	account := func(id int64, extra map[string]any) *Account {
		return &Account{
			ID:          id,
			Platform:    PlatformOpenAI,
			Type:        AccountTypeAPIKey,
			Status:      StatusActive,
			Schedulable: true,
			Credentials: map[string]any{"api_key": "sk-test"},
			Extra:       extra,
		}
	}
	return account(2, map[string]any{AccountExtraUnsupportedRequestFeatures: []any{RequestFeatureOfficeDocument}}), account(1, nil)
}

func TestOpenAIAccountScheduler_RequestFeatureVeto(t *testing.T) {
	declared, undeclared := newRequestFeatureOpenAIAccounts()
	scheduler := &defaultOpenAIAccountScheduler{service: &OpenAIGatewayService{}}
	req := OpenAIAccountScheduleRequest{RequestedModel: "gpt-5.4"}
	office := WithRequestFeatures(context.Background(), []string{RequestFeatureOfficeDocument})
	plain := context.Background()

	compatible, reason := scheduler.isAccountRequestCompatibleReason(office, declared, req)
	require.False(t, compatible, "带 Office 文档的请求跳过声明承接不了的账号")
	require.Equal(t, "request_feature_unsupported", reason)

	compatible, reason = scheduler.isAccountRequestCompatibleReason(office, undeclared, req)
	require.True(t, compatible, "没有声明的账号不受影响")
	require.Empty(t, reason)

	for _, account := range []*Account{declared, undeclared} {
		compatible, reason = scheduler.isAccountRequestCompatibleReason(plain, account, req)
		require.True(t, compatible, "不带该特征的请求两个账号都可选")
		require.Empty(t, reason)
	}

	// 更早的门先给出原因：模型不支持的账号不因为同时声明了特征而换一个说法。
	declared.Credentials["model_mapping"] = map[string]any{"gpt-4o": "gpt-4o"}
	compatible, reason = scheduler.isAccountRequestCompatibleReason(office, declared, req)
	require.False(t, compatible)
	require.NotEqual(t, "request_feature_unsupported", reason)
}

func TestOpenAICompatibleAccountEligibility_RequestFeatureVeto(t *testing.T) {
	declared, undeclared := newRequestFeatureOpenAIAccounts()
	office := WithRequestFeatures(context.Background(), []string{RequestFeatureOfficeDocument})
	plain := context.Background()
	eligibility := func(ctx context.Context, account *Account) string {
		return openAICompatibleAccountEligibilityFailureReasonBeforeProfit(ctx, account, PlatformOpenAI, "gpt-5.4", false, OpenAIEndpointCapabilityChatCompletions)
	}

	require.Equal(t, "request_feature_unsupported", eligibility(office, declared), "带 Office 文档的请求跳过声明承接不了的账号")
	require.Empty(t, eligibility(office, undeclared), "没有声明的账号不受影响")
	require.Empty(t, eligibility(plain, declared), "不带该特征的请求两个账号都可选")
	require.Empty(t, eligibility(plain, undeclared))

	require.False(t, isOpenAICompatibleAccountEligibleForRequestBeforeProfit(office, declared, PlatformOpenAI, "gpt-5.4", false, OpenAIEndpointCapabilityChatCompletions))
	require.True(t, isOpenAICompatibleAccountEligibleForRequestBeforeProfit(plain, declared, PlatformOpenAI, "gpt-5.4", false, OpenAIEndpointCapabilityChatCompletions))
	require.Equal(t, "request_feature_unsupported", openAICompatibleAccountEligibilityFailureReason(office, declared, PlatformOpenAI, "gpt-5.4", false, OpenAIEndpointCapabilityChatCompletions),
		"带利润门的完整判定给出同一个原因")

	declared.Credentials["model_mapping"] = map[string]any{"gpt-4o": "gpt-4o"}
	require.NotEmpty(t, eligibility(office, declared))
	require.NotEqual(t, "request_feature_unsupported", eligibility(office, declared), "更早的门先给出原因")
}

// 选号层面的同一件事，三条路径各走一遍：高级调度器、逐账号查负载的旧路径、批量查负载的旧路径。
// 声明承接不了的账号优先级更高，否决失效时旧路径会先选中它。
func TestOpenAIGatewayService_SelectAccountWithScheduler_RequestFeature(t *testing.T) {
	declared := Account{
		ID: 38001, Platform: PlatformOpenAI, Type: AccountTypeAPIKey,
		Status: StatusActive, Schedulable: true, Concurrency: 1, Priority: 0,
		Extra: map[string]any{AccountExtraUnsupportedRequestFeatures: []any{RequestFeatureOfficeDocument}},
	}
	undeclared := Account{
		ID: 38002, Platform: PlatformOpenAI, Type: AccountTypeAPIKey,
		Status: StatusActive, Schedulable: true, Concurrency: 1, Priority: 5,
	}
	office := WithRequestFeatures(context.Background(), []string{RequestFeatureOfficeDocument})
	plain := context.Background()

	for _, path := range []struct {
		name      string
		advanced  bool
		loadBatch bool
	}{
		{"advanced scheduler", true, true},
		{"legacy", false, false},
		{"legacy with load batch", false, true},
	} {
		t.Run(path.name, func(t *testing.T) {
			resetOpenAIAdvancedSchedulerSettingCacheForTest()
			t.Cleanup(resetOpenAIAdvancedSchedulerSettingCacheForTest)
			if path.advanced {
				openAIAdvancedSchedulerSettingCache.Store(&cachedOpenAIAdvancedSchedulerSetting{enabled: true, expiresAt: time.Now().Add(time.Minute).UnixNano()})
			}
			groupID := int64(10138)
			selectFrom := func(ctx context.Context, accounts ...Account) (*AccountSelectionResult, error) {
				cfg := &config.Config{}
				cfg.Gateway.Scheduling.LoadBatchEnabled = path.loadBatch
				svc := &OpenAIGatewayService{
					accountRepo:        schedulerTestOpenAIAccountRepo{accounts: accounts},
					cache:              &schedulerTestGatewayCache{},
					cfg:                cfg,
					concurrencyService: NewConcurrencyService(schedulerTestConcurrencyCache{}),
				}
				require.Equal(t, path.advanced, svc.isOpenAIAdvancedSchedulerEnabled(ctx))
				selection, _, err := svc.SelectAccountWithScheduler(ctx, &groupID, "", "", "gpt-5.1", nil, OpenAIUpstreamTransportAny, false)
				return selection, err
			}

			// 高级调度器按权重打分，同一批候选不保证每次选出同一个，多选几次。
			for range 20 {
				selection, err := selectFrom(office, declared, undeclared)
				require.NoError(t, err)
				require.NotNil(t, selection)
				require.NotNil(t, selection.Account)
				require.Equal(t, undeclared.ID, selection.Account.ID, "带 Office 文档的请求跳过声明承接不了的账号")
			}

			selection, err := selectFrom(plain, declared)
			require.NoError(t, err)
			require.NotNil(t, selection)
			require.NotNil(t, selection.Account)
			require.Equal(t, declared.ID, selection.Account.ID, "不带该特征的请求照常用它")

			if !path.advanced {
				selection, err = selectFrom(plain, declared, undeclared)
				require.NoError(t, err)
				require.NotNil(t, selection)
				require.NotNil(t, selection.Account)
				require.Equal(t, declared.ID, selection.Account.ID, "旧路径按优先级选，不带该特征的请求先用优先级高的")
			}

			selection, err = selectFrom(office, declared)
			require.Error(t, err, "只剩声明承接不了的账号时没有可用账号")
			require.Nil(t, selection)
		})
	}
}
