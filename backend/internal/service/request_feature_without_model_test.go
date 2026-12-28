//go:build unit

package service

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
)

// 否决看的是请求带的特征，与请求有没有写模型名无关。

// 负载感知选号：主上游（账号 1）优先，兜底上游（账号 2）声明读不了 Office 文档。
func TestSelectAccountWithLoadAwareness_RequestFeature_WithoutModelName(t *testing.T) {
	office := requestFeatureGeminiCtx(RequestFeatureOfficeDocument)
	plain := requestFeatureGeminiCtx()
	primaryFull := map[int64]*AccountLoadInfo{1: {AccountID: 1, CurrentConcurrency: 2, LoadRate: 100}}

	t.Run("office request does not overflow to the declared account", func(t *testing.T) {
		f := newRequestFeatureGeminiFixture(nil)
		f.concurrencyCache.loadMap = primaryFull
		result, err := f.svc.SelectAccountWithLoadAwareness(office, nil, "s-office", "", nil, "", 0)
		require.NoError(t, err)
		require.Equal(t, int64(1), result.Account.ID)
		require.False(t, result.Acquired)
		require.NotNil(t, result.WaitPlan)
		require.NotEqual(t, int64(2), f.cache.sessionBindings["s-office"])
	})

	t.Run("other requests still overflow to it", func(t *testing.T) {
		f := newRequestFeatureGeminiFixture(nil)
		f.concurrencyCache.loadMap = primaryFull
		result, err := f.svc.SelectAccountWithLoadAwareness(plain, nil, "s-plain", "", nil, "", 0)
		require.NoError(t, err)
		require.Equal(t, int64(2), result.Account.ID)
		require.True(t, result.Acquired)
	})

	t.Run("office request leaves a session bound to the declared account", func(t *testing.T) {
		f := newRequestFeatureGeminiFixture(map[string]int64{"s-sticky": 2})
		result, err := f.svc.SelectAccountWithLoadAwareness(office, nil, "s-sticky", "", nil, "", 0)
		require.NoError(t, err)
		require.Equal(t, int64(1), result.Account.ID)
		require.Equal(t, int64(1), f.cache.sessionBindings["s-sticky"])
	})

	t.Run("other requests keep the session where it is", func(t *testing.T) {
		f := newRequestFeatureGeminiFixture(map[string]int64{"s-sticky": 2})
		result, err := f.svc.SelectAccountWithLoadAwareness(plain, nil, "s-sticky", "", nil, "", 0)
		require.NoError(t, err)
		require.Equal(t, int64(2), result.Account.ID)
		require.Equal(t, int64(2), f.cache.sessionBindings["s-sticky"])
	})

	t.Run("office request leaves no account when the other one already failed", func(t *testing.T) {
		f := newRequestFeatureGeminiFixture(nil)
		result, err := f.svc.SelectAccountWithLoadAwareness(office, nil, "s-office", "", map[int64]struct{}{1: {}}, "", 0)
		require.ErrorIs(t, err, ErrNoAvailableAccounts)
		require.Nil(t, result)

		result, err = f.svc.SelectAccountWithLoadAwareness(plain, nil, "s-plain", "", map[int64]struct{}{1: {}}, "", 0)
		require.NoError(t, err)
		require.Equal(t, int64(2), result.Account.ID)
	})
}

// 负载批量查询关闭时的单平台旧选号路径。这里声明读不了 Office 文档的账号优先级更高。
func TestSelectAccountForModelWithPlatform_RequestFeature(t *testing.T) {
	office := WithRequestFeatures(context.Background(), []string{RequestFeatureOfficeDocument})
	plain := context.Background()
	variant := requestFeatureMixedVariant{"gemini", PlatformGemini, requestFeatureTestModel, false}

	for _, model := range []string{requestFeatureTestModel, ""} {
		name := "with a model name"
		if model == "" {
			name = "without a model name"
		}
		t.Run(name, func(t *testing.T) {
			selectAccount := func(f *requestFeatureMixedFixture, ctx context.Context, sessionHash string, excluded map[int64]struct{}) (*Account, error) {
				return f.svc.selectAccountForModelWithPlatform(ctx, f.groupID, sessionHash, model, excluded, PlatformGemini)
			}

			t.Run("office request skips the declared account", func(t *testing.T) {
				account, err := selectAccount(newRequestFeatureMixedFixture(variant, nil), office, "", nil)
				require.NoError(t, err)
				require.Equal(t, requestFeatureMixedUndeclared, account.ID)
			})

			t.Run("other requests still use it first", func(t *testing.T) {
				account, err := selectAccount(newRequestFeatureMixedFixture(variant, nil), plain, "", nil)
				require.NoError(t, err)
				require.Equal(t, requestFeatureMixedDeclared, account.ID)
			})

			t.Run("office request leaves no account when the other one already failed", func(t *testing.T) {
				account, err := selectAccount(newRequestFeatureMixedFixture(variant, nil), office, "", map[int64]struct{}{requestFeatureMixedUndeclared: {}})
				require.ErrorIs(t, err, ErrNoAvailableAccounts)
				require.Nil(t, account)
			})

			t.Run("office request leaves a session bound to the declared account", func(t *testing.T) {
				f := newRequestFeatureMixedFixture(variant, map[string]int64{"s-sticky": requestFeatureMixedDeclared})
				account, err := selectAccount(f, office, "s-sticky", nil)
				require.NoError(t, err)
				require.Equal(t, requestFeatureMixedUndeclared, account.ID)
				require.Equal(t, requestFeatureMixedUndeclared, f.cache.sessionBindings["s-sticky"])
			})

			t.Run("other requests keep the session where it is", func(t *testing.T) {
				f := newRequestFeatureMixedFixture(variant, map[string]int64{"s-sticky": requestFeatureMixedDeclared})
				account, err := selectAccount(f, plain, "s-sticky", nil)
				require.NoError(t, err)
				require.Equal(t, requestFeatureMixedDeclared, account.ID)
				require.Equal(t, requestFeatureMixedDeclared, f.cache.sessionBindings["s-sticky"])
			})
		})
	}
}
